package credential_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/credential"
	_ "github.com/werbot/werbot/internal/gateway/secrets/vault" //nolint:depguard // the server links the vault kind (internal/app/connectors.go); tests need its Describer
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// fakeKind is the licensed kind "fake_sm" of scheme "fake".
type fakeKind struct{}

func (fakeKind) Kind() string         { return "fake_sm" }
func (fakeKind) Scheme() string       { return "fake" }
func (fakeKind) Feature() sdk.Feature { return sdk.FeatureCloudSecrets }

func (fakeKind) Fetch(context.Context, secrets.Store, secrets.Ref, secrets.Auth) ([]byte, error) {
	return nil, secrets.ErrUnavailable
}

func (fakeKind) AuthMethods() map[string]secrets.Material {
	return map[string]secrets.Material{"cert": secrets.MaterialCert, "key": secrets.MaterialSecret,
		"password": secrets.MaterialSecret, "oidc": secrets.MaterialJWT}
}

// ValidateStore refuses a namespace and defaults the audience.
func (fakeKind) ValidateStore(s secrets.Store) (secrets.Store, error) {
	if s.Namespace != "" {
		return secrets.Store{}, errors.New("namespace is not used by fake stores")
	}
	cfg := maps.Clone(s.AuthConfig)
	if cfg == nil {
		cfg = map[string]string{}
	}
	if cfg["audience"] == "" {
		cfg["audience"] = "fake-aud"
	}
	s.AuthConfig = cfg
	return s, nil
}

func (fakeKind) ValidateRef(_ secrets.Store, r secrets.Ref) error {
	if r.VersionID == "bad" {
		return errors.New("fake version is invalid")
	}
	return nil
}

// plainKind is registered without Describer: the API never offers it.
type plainKind struct{}

func (plainKind) Kind() string { return "plain_sm" }

func (plainKind) Fetch(context.Context, secrets.Store, secrets.Ref, secrets.Auth) ([]byte, error) {
	return nil, secrets.ErrUnavailable
}

// rewriteKind is a core-like kind whose ValidateStore rewrites the kind and
// the method it is given.
type rewriteKind struct{ plainKind }

func (rewriteKind) Kind() string         { return "rewrite_sm" }
func (rewriteKind) Scheme() string       { return "rewrite" }
func (rewriteKind) Feature() sdk.Feature { return "" }

func (rewriteKind) AuthMethods() map[string]secrets.Material {
	return map[string]secrets.Material{"cert": secrets.MaterialCert}
}

func (rewriteKind) ValidateStore(s secrets.Store) (secrets.Store, error) {
	s.Kind, s.AuthMethod = "vault", "token"
	return s, nil
}

func (rewriteKind) ValidateRef(secrets.Store, secrets.Ref) error { return nil }

func TestMain(m *testing.M) {
	secrets.Register(fakeKind{})
	secrets.Register(plainKind{})
	secrets.Register(rewriteKind{})
	os.Exit(m.Run())
}

func grant(enforce, configure bool) func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant {
	return func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant {
		return sdk.Grant{Enforce: enforce, Configure: configure}
	}
}

// fake is a fake_sm store named name with method; key and password bring a secret.
func (e storeEnv) fake(name, method string) credential.SecretStoreInput {
	in := credential.SecretStoreInput{Kind: "fake_sm", Name: name, Address: "https://fake.example", AuthMethod: method,
		PoolIDs: []uuid.UUID{e.f.GatewayID}}
	if method == "key" || method == "password" {
		in.AuthSecret = authMarker
	}
	return in
}

// count is the number of rows of query.
func (e storeEnv) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.sys.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestCreateSecretStoreKinds(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	got, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "cert"))
	require.NoError(t, err)
	assert.Equal(t, "fake_sm", got.Kind)
	assert.Equal(t, map[string]string{"audience": "fake-aud"}, got.AuthConfig, "the kind's defaults are stored")
	assert.False(t, got.HasAuthSecret)
	assert.Equal(t, "fake_sm", e.auditData(t, "secret_store.create", got.ID)["kind"])

	for name, c := range map[string]struct {
		mutate func(*credential.SecretStoreInput)
		want   error
	}{
		"unknown kind":         {func(in *credential.SecretStoreInput) { in.Kind = "nope" }, credential.ErrUnknownKind},
		"kind without rules":   {func(in *credential.SecretStoreInput) { in.Kind = "plain_sm" }, credential.ErrUnknownKind},
		"unknown method":       {func(in *credential.SecretStoreInput) { in.AuthMethod = "nope" }, credential.ErrUnknownAuthMethod},
		"method of vault":      {func(in *credential.SecretStoreInput) { in.AuthMethod = "approle" }, credential.ErrUnknownAuthMethod},
		"secret method bare":   {func(in *credential.SecretStoreInput) { in.AuthMethod = "key" }, apperr.ErrInvalidArgument},
		"cert with secret":     {func(in *credential.SecretStoreInput) { in.AuthSecret = "x" }, apperr.ErrInvalidArgument},
		"jwt with secret":      {func(in *credential.SecretStoreInput) { in.AuthMethod, in.AuthSecret = "oidc", "x" }, apperr.ErrInvalidArgument},
		"kind refuses a store": {func(in *credential.SecretStoreInput) { in.Namespace = "ns" }, apperr.ErrInvalidArgument},
	} {
		in := e.fake("other", "cert")
		c.mutate(&in)
		_, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
		assert.ErrorIs(t, err, c.want, name)
	}
	in := e.fake("other", "cert")
	in.Namespace = "ns"
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, in)
	assert.EqualError(t, err, "invalid argument: namespace is not used by fake stores", "the kind's text reaches the client")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM secret_store"), "refusals store nothing")

	v, err := e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("vlt"))
	require.NoError(t, err)
	assert.Equal(t, "vault", v.Kind, "kind \"\" is vault")
	bad := e.jwt("vlt-2")
	bad.Address = "ftp://v"
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, bad)
	assert.EqualError(t, err, "invalid argument: address must be an http or https url without credentials, query or fragment, up to 2048 bytes",
		"vault keeps its P3 text")
}

func TestSecretStoreLicenseGate(t *testing.T) {
	e := storeSetup(t)
	gates := []struct {
		name  string
		grant func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant
		want  error
	}{
		{"no license", nil, credential.ErrNotLicensed},
		{"not enforced", grant(false, false), credential.ErrNotLicensed},
		{"expired", grant(true, false), credential.ErrLicenseExpired},
	}
	for _, g := range gates {
		e.svc.License = g.grant
		_, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "cert"))
		assert.ErrorIs(t, err, g.want, g.name)
	}
	e.svc.License = grant(true, true)
	s, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "cert"))
	require.NoError(t, err, "control: a licensed kind is created")
	changed := e.fake("main", "cert")
	changed.Address = "https://changed.example"
	for _, g := range gates {
		e.svc.License = g.grant
		_, err := e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, changed)
		assert.ErrorIs(t, err, g.want, g.name)
	}
	list, err := e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	assert.Equal(t, "https://fake.example", list[0].Address, "refused updates change nothing")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action LIKE 'secret_store.%'"), "refusals are not audited")

	e.svc.License = nil
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("vlt"))
	require.NoError(t, err, "vault needs no license")
	require.NoError(t, e.svc.DeleteSecretStore(e.ctx, e.p, s.ID), "an unused store is deleted without a license")
}

// TestUnknownKindStoreCleanup: a store whose kind is no longer in the
// binary (EE → CE) is listed and deleted, never changed or referenced (C32).
func TestUnknownKindStoreCleanup(t *testing.T) {
	e := storeSetup(t)
	s, err := e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("main"))
	require.NoError(t, err)
	_, err = e.sys.Exec(context.Background(), "UPDATE secret_store SET kind = 'gone' WHERE id = $1", s.ID)
	require.NoError(t, err)

	list, err := e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "gone", list[0].Kind)
	_, err = e.svc.UpdateSecretStore(e.ctx, e.p, s.ID, e.jwt("main"))
	assert.ErrorIs(t, err, credential.ErrUnknownKind)
	err = e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, "password", appRef)
	assert.ErrorIs(t, err, credential.ErrUnknownKind)
	require.NoError(t, e.svc.DeleteSecretStore(e.ctx, e.p, s.ID))
}

// TestStoreKeepsCheckedKindAndMethod: the stored kind and method are the
// ones the license and material checks ran on, whatever ValidateStore returns.
func TestStoreKeepsCheckedKindAndMethod(t *testing.T) {
	e := storeSetup(t)
	in := e.fake("main", "cert")
	in.Kind = "rewrite_sm"
	got, err := e.svc.CreateSecretStore(e.ctx, e.p, in)
	require.NoError(t, err)
	assert.Equal(t, "rewrite_sm", got.Kind)
	assert.Equal(t, "cert", got.AuthMethod)
	got, err = e.svc.UpdateSecretStore(e.ctx, e.p, got.ID, in)
	require.NoError(t, err)
	assert.Equal(t, "rewrite_sm", got.Kind)
	assert.Equal(t, "cert", got.AuthMethod)
}
