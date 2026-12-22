package credential_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// authMarker stands for a secret_id; tests only check it never shows up.
const authMarker = "sid-marker"

type storeEnv struct {
	pool *pgxpool.Pool
	sys  *pgxpool.Pool // werbot_system: test SQL
	f    dbtest.Fixture
	p    principal.Principal
	ctx  context.Context
	box  *secretbox.Box
	svc  *credential.Service
}

func storeSetup(t *testing.T) storeEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	p := f.Principal(f.OwnerID)
	b := box(t, key(1))
	return storeEnv{pool, dbtest.SystemPool(t, pool), f, p, principal.With(context.Background(), p), b, newService(t, pool, b)}
}

// approle is a valid approle store "main" offered to the pool of f.ResourceID.
func (e storeEnv) approle() credential.SecretStoreInput {
	return credential.SecretStoreInput{Name: "main", Address: "https://vault.example:8200", AuthMethod: "approle",
		AuthSecret: authMarker, AuthConfig: map[string]string{"role_id": "r1"}, PoolIDs: []uuid.UUID{e.f.GatewayID}}
}

// jwt is a valid jwt store named name offered to the pool of f.ResourceID.
func (e storeEnv) jwt(name string) credential.SecretStoreInput {
	return credential.SecretStoreInput{Name: name, Address: "https://vault.example", AuthMethod: "jwt",
		AuthConfig: map[string]string{"role": "werbot"}, PoolIDs: []uuid.UUID{e.f.GatewayID}}
}

// sealed is the stored auth secret of store id.
func (e storeEnv) sealed(t *testing.T, id uuid.UUID) (ciphertext []byte, keyID *string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT auth_secret_ciphertext, key_id FROM secret_store WHERE id = $1", id).Scan(&ciphertext, &keyID))
	return ciphertext, keyID
}

// auditData is the data of the only action event on target id.
func (e storeEnv) auditData(t *testing.T, action string, id uuid.UUID) map[string]any {
	t.Helper()
	var data map[string]any
	var targetType string
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT target_type, data FROM audit_event WHERE action = $1 AND target_id = $2", action, id.String()).Scan(&targetType, &data))
	assert.Equal(t, "secret_store", targetType)
	return data
}

func TestCreateSecretStore(t *testing.T) {
	e := storeSetup(t)
	created, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)

	list, err := e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	require.Len(t, list, 1)
	got := list[0]
	assert.Equal(t, created, got)
	assert.Equal(t, "main", got.Name)
	assert.Equal(t, "vault", got.Kind)
	assert.Equal(t, "approle", got.AuthMethod)
	assert.True(t, got.HasAuthSecret)
	assert.Equal(t, map[string]string{"role_id": "r1"}, got.AuthConfig)
	assert.Equal(t, map[string]int{}, got.KVMounts)
	assert.Equal(t, []uuid.UUID{e.f.GatewayID}, got.PoolIDs)
	assert.False(t, got.CreatedAt.IsZero())

	ct, keyID := e.sealed(t, got.ID)
	if bytes.Contains(ct, []byte(authMarker)) {
		t.Fatal("auth secret stored in plain text")
	}
	require.NotNil(t, keyID)
	assert.NotEqual(t, e.box.KeyID(), *keyID)
	plain, err := orgKeys(t, e.pool, e.box).Open(t.Context(), e.f.OrgID, ct, *keyID)
	require.NoError(t, err)
	if string(plain) != authMarker {
		t.Fatal("sealed auth secret does not open to the given one")
	}
	var createdBy uuid.UUID
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT created_by FROM secret_store WHERE id = $1", got.ID).Scan(&createdBy))
	assert.Equal(t, e.f.OwnerID, createdBy)

	data := e.auditData(t, "secret_store.create", got.ID)
	assert.Equal(t, map[string]any{"name": "main", "kind": "vault", "address": "https://vault.example:8200", "auth_method": "approle"}, data)
	var raw string
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT string_agg(data::text, ' ') FROM audit_event").Scan(&raw))
	if strings.Contains(raw, authMarker) {
		t.Fatal("auth secret in audit data")
	}
}

func TestSecretStoreValidation(t *testing.T) {
	e := storeSetup(t)
	otherOrgPool := dbtest.Gateway(t, e.pool, dbtest.Org(t, e.pool), "gw-x")
	many := func(n int) []uuid.UUID {
		ids := make([]uuid.UUID, n)
		for i := range ids {
			ids[i] = uuid.New()
		}
		return ids
	}
	mounts := map[string]int{}
	for i := range 65 {
		mounts["m"+strings.Repeat("x", i)] = 2
	}
	for name, mutate := range map[string]func(*credential.SecretStoreInput){
		"name upper":          func(in *credential.SecretStoreInput) { in.Name = "Main" },
		"name empty":          func(in *credential.SecretStoreInput) { in.Name = "" },
		"name long":           func(in *credential.SecretStoreInput) { in.Name = strings.Repeat("a", 64) },
		"address ftp":         func(in *credential.SecretStoreInput) { in.Address = "ftp://v" },
		"address userinfo":    func(in *credential.SecretStoreInput) { in.Address = "https://u:p@v" },
		"address query":       func(in *credential.SecretStoreInput) { in.Address = "https://v?x=1" },
		"address empty query": func(in *credential.SecretStoreInput) { in.Address = "https://v?" },
		"address fragment":    func(in *credential.SecretStoreInput) { in.Address = "https://v#f" },
		"address empty":       func(in *credential.SecretStoreInput) { in.Address = "" },
		"address no host":     func(in *credential.SecretStoreInput) { in.Address = "https://" },
		"address relative":    func(in *credential.SecretStoreInput) { in.Address = "vault.example" },
		"address long":        func(in *credential.SecretStoreInput) { in.Address = "https://v/" + strings.Repeat("a", 2040) },
		"ca_pem junk":         func(in *credential.SecretStoreInput) { in.CAPEM = "junk" },
		"ca_pem long":         func(in *credential.SecretStoreInput) { in.CAPEM = strings.Repeat("a", 65537) },
		"kv mount nested":     func(in *credential.SecretStoreInput) { in.KVMounts = map[string]int{"a/b": 2} },
		"kv mount dotdot":     func(in *credential.SecretStoreInput) { in.KVMounts = map[string]int{"..": 2} },
		"kv version 3":        func(in *credential.SecretStoreInput) { in.KVMounts = map[string]int{"kv": 3} },
		"kv too many":         func(in *credential.SecretStoreInput) { in.KVMounts = mounts },
		"method unknown":      func(in *credential.SecretStoreInput) { in.AuthMethod = "ldap" },
		"jwt without role":    func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"audience": "a"} },
		"unknown config key":  func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"role": "r", "foo": "x"} },
		"role_id on jwt":      func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"role": "r", "role_id": "x"} },
		"role control char":   func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"role": "r\n"} },
		"role long": func(in *credential.SecretStoreInput) {
			in.AuthConfig = map[string]string{"role": strings.Repeat("r", 257)}
		},
		"audience empty":      func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"role": "r", "audience": ""} },
		"config mount nested": func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"role": "r", "mount": "a/b"} },
		"config mount dot":    func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"role": "r", "mount": "."} },
		"config mount dotdot": func(in *credential.SecretStoreInput) { in.AuthConfig = map[string]string{"role": "r", "mount": ".."} },
		"config mount long": func(in *credential.SecretStoreInput) {
			in.AuthConfig = map[string]string{"role": "r", "mount": strings.Repeat("m", 129)}
		},
		"namespace leading slash":  func(in *credential.SecretStoreInput) { in.Namespace = "/a" },
		"namespace trailing slash": func(in *credential.SecretStoreInput) { in.Namespace = "a/" },
		"namespace empty segment":  func(in *credential.SecretStoreInput) { in.Namespace = "a//b" },
		"namespace dotdot":         func(in *credential.SecretStoreInput) { in.Namespace = "a/../b" },
		"namespace dot":            func(in *credential.SecretStoreInput) { in.Namespace = "." },
		"namespace space":          func(in *credential.SecretStoreInput) { in.Namespace = "a b" },
		"namespace segment long":   func(in *credential.SecretStoreInput) { in.Namespace = strings.Repeat("n", 65) },
		"namespace long":           func(in *credential.SecretStoreInput) { in.Namespace = strings.Repeat("n/", 128) + "n" },
		"secret on jwt":            func(in *credential.SecretStoreInput) { in.AuthSecret = "x" },
		"approle without role_id": func(in *credential.SecretStoreInput) {
			in.AuthMethod, in.AuthConfig, in.AuthSecret = "approle", nil, "x"
		},
		"approle without secret": func(in *credential.SecretStoreInput) {
			in.AuthMethod, in.AuthConfig = "approle", map[string]string{"role_id": "r"}
		},
		"token without secret": func(in *credential.SecretStoreInput) { in.AuthMethod, in.AuthConfig = "token", nil },
		"token with config":    func(in *credential.SecretStoreInput) { in.AuthMethod, in.AuthSecret = "token", "x" },
		"auth secret long": func(in *credential.SecretStoreInput) {
			in.AuthMethod, in.AuthConfig, in.AuthSecret = "token", nil, strings.Repeat("s", 4097)
		},
		"kubernetes audience": func(in *credential.SecretStoreInput) {
			in.AuthMethod, in.AuthConfig = "kubernetes", map[string]string{"role": "r", "audience": "a"}
		},
		"pools empty":                func(in *credential.SecretStoreInput) { in.PoolIDs = nil },
		"pools 65":                   func(in *credential.SecretStoreInput) { in.PoolIDs = many(65) },
		"pool of another org":        func(in *credential.SecretStoreInput) { in.PoolIDs = []uuid.UUID{otherOrgPool} },
		"pool unknown":               func(in *credential.SecretStoreInput) { in.PoolIDs = []uuid.UUID{e.f.GatewayID, uuid.New()} },
		"pool duplicate":             func(in *credential.SecretStoreInput) { in.PoolIDs = []uuid.UUID{e.f.GatewayID, e.f.GatewayID} },
		"pools of org and other org": func(in *credential.SecretStoreInput) { in.PoolIDs = []uuid.UUID{e.f.GatewayID, otherOrgPool} },
	} {
		in := e.jwt("main")
		mutate(&in)
		_, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	list, err := e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	assert.Empty(t, list)

	full := e.jwt("full-1")
	full.Namespace = "team-a/app_1.x"
	full.CAPEM = string(certKey(t))
	full.KVMounts = map[string]int{"secret": 2, "kv.v1": 1}
	full.AuthConfig = map[string]string{"role": "werbot", "mount": "jwt-werbot", "audience": "openbao"}
	full.PoolIDs = []uuid.UUID{e.f.GatewayID, e.f.OtherGatewayID}
	got, err := e.svc.CreateSecretStore(e.ctx, e.p, full)
	require.NoError(t, err)
	assert.Equal(t, full.KVMounts, got.KVMounts)
	assert.Equal(t, full.Namespace, got.Namespace)
	assert.Equal(t, full.CAPEM, got.CAPEM)
	assert.False(t, got.HasAuthSecret)
	for name, in := range map[string]credential.SecretStoreInput{
		"http":       {Name: "plain", Address: "http://10.0.0.1:8200/", AuthMethod: "kubernetes", AuthConfig: map[string]string{"role": "r"}, PoolIDs: []uuid.UUID{e.f.GatewayID}},
		"token":      {Name: "tok", Address: "https://v", AuthMethod: "token", AuthSecret: "t", PoolIDs: []uuid.UUID{e.f.GatewayID}},
		"approle ok": {Name: "ar", Address: "https://v", AuthMethod: "approle", AuthSecret: "s", AuthConfig: map[string]string{"role_id": "r", "mount": "approle"}, PoolIDs: []uuid.UUID{e.f.GatewayID}},
	} {
		_, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
		assert.NoError(t, err, name)
	}
}

func TestSecretStoreNameUnique(t *testing.T) {
	e := storeSetup(t)
	_, err := e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("main"))
	require.NoError(t, err)
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("main"))
	assert.ErrorIs(t, err, apperr.ErrAlreadyExists)

	orgB := dbtest.Org(t, e.pool)
	pB := principal.Principal{UserID: dbtest.User(t, e.pool, orgB, principal.RoleOwner), OrgID: orgB, Role: principal.RoleOwner}
	in := e.jwt("main")
	in.PoolIDs = []uuid.UUID{dbtest.Gateway(t, e.pool, orgB, "gw")}
	_, err = e.svc.CreateSecretStore(principal.With(context.Background(), pB), pB, in)
	assert.NoError(t, err, "names are unique per organization")
}

func TestSecretStoreOrgIsolation(t *testing.T) {
	e := storeSetup(t)
	a, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)

	orgB := dbtest.Org(t, e.pool)
	pB := principal.Principal{UserID: dbtest.User(t, e.pool, orgB, principal.RoleOwner), OrgID: orgB, Role: principal.RoleOwner}
	ctxB := principal.With(context.Background(), pB)
	list, err := e.svc.ListSecretStores(ctxB, pB)
	require.NoError(t, err)
	assert.Empty(t, list)

	in := e.jwt("main")
	in.PoolIDs = []uuid.UUID{dbtest.Gateway(t, e.pool, orgB, "gw")}
	_, err = e.svc.UpdateSecretStore(ctxB, pB, a.ID, in)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	assert.ErrorIs(t, e.svc.DeleteSecretStore(ctxB, pB, a.ID), apperr.ErrNotFound)

	list, err = e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	assert.Equal(t, []credential.SecretStore{a}, list, "org A store untouched")
}

func TestSecretStoreInputLogRedacted(t *testing.T) {
	var buf bytes.Buffer
	in := credential.SecretStoreInput{Name: "main", AuthMethod: "approle", AuthSecret: authMarker}
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("store", "in", in)
	if strings.Contains(buf.String(), authMarker) {
		t.Fatal("auth secret in log")
	}
	assert.Contains(t, buf.String(), `"name":"main"`)
}
