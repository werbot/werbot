package system_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/system"
)

type licEnv struct {
	pool *pgxpool.Pool
	sys  *pgxpool.Pool // werbot_system: test SQL
	f    dbtest.Fixture
	priv ed25519.PrivateKey
	now  time.Time
	lic  *system.Licenses
	h    *system.LicenseHandler
	logs *bytes.Buffer
}

// newLicEnv is a seeded database with Licenses trusting the test key "test".
func newLicEnv(t *testing.T) licEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	e := licEnv{pool: pool, sys: dbtest.SystemPool(t, pool), f: dbtest.Seed(t, pool), priv: priv, now: time.Now().UTC().Truncate(time.Second), logs: &bytes.Buffer{}}
	e.lic = system.NewLicenses(system.LicenseConfig{Pool: pool, Keys: map[string]ed25519.PublicKey{"test": pub},
		Now: func() time.Time { return e.now }, Logger: slog.New(slog.NewTextHandler(e.logs, nil))})
	require.NoError(t, e.lic.Load(context.Background()))
	require.NotEqual(t, uuid.Nil, e.lic.InstallationID())
	e.h = system.NewLicenseHandler(e.lic)
	e.setAdmin(t, e.f.OwnerID, true)
	return e
}

// setAdmin gives user the right of an instance admin or takes it.
func (e licEnv) setAdmin(t *testing.T, user uuid.UUID, admin bool) {
	t.Helper()
	_, err := e.sys.Exec(context.Background(), "UPDATE users SET instance_admin = $2 WHERE id = $1", user, admin)
	require.NoError(t, err)
}

// payload is a saml license for this installation, valid for a year.
func (e licEnv) payload() license.Payload {
	return license.Payload{V: 1, ID: "lic-1", KID: "test", Customer: "Acme", Aud: e.lic.InstallationID().String(),
		IssuedAt: e.now.Add(-time.Hour), ExpiresAt: e.now.AddDate(1, 0, 0), Features: []string{"saml"},
		Limits: license.Limits{ActiveUsers: 5, ActiveAgents: 2}}
}

func (e licEnv) token(t *testing.T, edit func(*license.Payload)) string {
	t.Helper()
	p := e.payload()
	if edit != nil {
		edit(&p)
	}
	tok, err := license.Sign(p, e.priv)
	require.NoError(t, err)
	return tok
}

// as is the context of a user of e.f; the owner is the instance admin.
func (e licEnv) as(userID uuid.UUID) context.Context {
	p := e.f.Principal(userID)
	p.InstanceAdmin = userID == e.f.OwnerID
	return principal.With(context.Background(), p)
}

func (e licEnv) set(ctx context.Context, token string) (*connect.Response[werbotv1.SetLicenseResponse], error) {
	return e.h.SetLicense(ctx, connect.NewRequest(&werbotv1.SetLicenseRequest{Token: token}))
}

func (e licEnv) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

// listen returns a receiver of the next werbot_license_changed payload.
func (e licEnv) listen(t *testing.T) func() string {
	t.Helper()
	conn, err := e.pool.Acquire(context.Background())
	require.NoError(t, err)
	t.Cleanup(conn.Release)
	_, err = conn.Exec(context.Background(), "LISTEN werbot_license_changed")
	require.NoError(t, err)
	return func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		n, err := conn.Conn().WaitForNotification(ctx)
		require.NoError(t, err)
		return n.Payload
	}
}

func assertCode(t *testing.T, err error, code connect.Code, msg string) {
	t.Helper()
	assert.Equal(t, code, connect.CodeOf(err), msg)
	if ce := (*connect.Error)(nil); msg != "" && assert.ErrorAs(t, err, &ce) {
		assert.Equal(t, msg, ce.Message())
	}
}

func TestSetLicense(t *testing.T) {
	e := newLicEnv(t)
	next := e.listen(t)

	res, err := e.set(e.as(e.f.OwnerID), e.token(t, nil))
	require.NoError(t, err)
	got := res.Msg.GetLicense()
	assert.Equal(t, "lic-1", got.GetLicenseId())
	assert.Equal(t, "Acme", got.GetCustomer())
	assert.Equal(t, "valid", got.GetStatus())
	assert.Equal(t, e.lic.InstallationID().String(), got.GetInstallationId())
	assert.Equal(t, []string{"saml"}, got.GetFeatures())
	assert.Equal(t, int32(5), got.GetLimits().GetActiveUsers())
	assert.Equal(t, int32(2), got.GetLimits().GetActiveAgents())
	assert.True(t, e.now.AddDate(1, 0, 0).Equal(got.GetExpiresAt().AsTime()))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license WHERE id = 'lic-1' AND state = 'valid' AND kid = 'test' AND uploaded_by = $1", e.f.OwnerID))
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM audit_event WHERE action = 'license.set' AND org_id IS NULL
		AND actor_user_id = $1 AND target_type = 'license' AND target_id = 'lic-1' AND data->>'license_id' = 'lic-1'
		AND data->>'customer' = 'Acme' AND data->'features' = '["saml"]'`, e.f.OwnerID))
	assert.Empty(t, next())
	assert.Equal(t, "lic-1", e.lic.Current().Payload.ID, "the writing replica reads its own upload")
	assert.Equal(t, license.StatusValid, e.lic.Current().Status)

	_, err = e.set(e.as(e.f.OwnerID), e.token(t, func(p *license.Payload) { p.ID = "lic-2"; p.ExpiresAt = e.now.AddDate(0, 0, 20) }))
	require.NoError(t, err)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license"), "a second upload replaces the license")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license WHERE id = 'lic-2' AND state = 'warning'"))
	assert.Equal(t, license.StatusWarning, e.lic.Current().Status)
	assert.Empty(t, next())
}

func TestSetLicenseRejects(t *testing.T) {
	e := newLicEnv(t)
	owner := e.as(e.f.OwnerID)
	_, err := e.set(owner, e.token(t, nil))
	require.NoError(t, err, "control: the owner uploads a good token")
	_, err = e.sys.Exec(context.Background(), "DELETE FROM license")
	require.NoError(t, err)

	_, other, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	foreign, err := license.Sign(e.payload(), other)
	require.NoError(t, err)
	agent := e.f.Principal(e.f.OwnerID)
	agent.InstanceAdmin = true
	run := uuid.New()
	agent.AgentID, agent.RunID = &run, &run

	assertCode(t, func() error { _, err := e.set(context.Background(), e.token(t, nil)); return err }(), connect.CodeUnauthenticated, "")
	for _, ctx := range []context.Context{e.as(e.f.AdminID), e.as(e.f.MemberID), principal.With(context.Background(), agent)} {
		_, err = e.set(ctx, e.token(t, nil))
		assertCode(t, err, connect.CodePermissionDenied, "")
	}
	for token, msg := range map[string]string{
		"not a license": "license: malformed",
		e.token(t, func(p *license.Payload) { p.KID = "x" }): "license: unknown key",
		foreign: "license: bad signature",
		e.token(t, func(p *license.Payload) { p.Aud = uuid.NewString() }):                                                 "license: wrong installation",
		e.token(t, func(p *license.Payload) { p.ExpiresAt = e.now }):                                                      "license: expired",
		e.token(t, func(p *license.Payload) { p.ExpiresAt, p.IssuedAt = e.now.Add(-time.Hour), e.now.Add(-2*time.Hour) }): "license: expired",
	} {
		_, err = e.set(owner, token)
		assertCode(t, err, connect.CodeInvalidArgument, msg)
	}
	assert.Zero(t, e.count(t, "SELECT count(*) FROM license"), "a refused token stores nothing")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'license.set'"), "only the control upload is audited")
}

func TestDeleteLicense(t *testing.T) {
	e := newLicEnv(t)
	_, err := e.set(e.as(e.f.OwnerID), e.token(t, nil))
	require.NoError(t, err)
	next := e.listen(t)
	del := func(ctx context.Context) error {
		_, err := e.h.DeleteLicense(ctx, connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
		return err
	}

	for _, id := range []uuid.UUID{e.f.MemberID, e.f.AdminID} {
		assertCode(t, del(e.as(id)), connect.CodePermissionDenied, "")
	}
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license"), "a refused delete keeps the license")

	require.Equal(t, license.StatusValid, e.lic.Current().Status)
	require.NoError(t, del(e.as(e.f.OwnerID)))
	assert.Zero(t, e.count(t, "SELECT count(*) FROM license"))
	assert.Equal(t, license.StatusNone, e.lic.Current().Status, "the writing replica reads its own delete")
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM audit_event WHERE action = 'license.delete' AND org_id IS NULL
		AND actor_user_id = $1 AND target_id = 'lic-1' AND data->>'license_id' = 'lic-1'`, e.f.OwnerID))
	assert.Empty(t, next())

	assertCode(t, del(e.as(e.f.OwnerID)), connect.CodeNotFound, "")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'license.delete'"))
}

func TestGetLicenseOmitsToken(t *testing.T) {
	e := newLicEnv(t)
	get := func(ctx context.Context) (*werbotv1.License, error) {
		res, err := e.h.GetLicense(ctx, connect.NewRequest(&werbotv1.GetLicenseRequest{}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetLicense(), nil
	}
	none, err := get(e.as(e.f.OwnerID))
	require.NoError(t, err)
	assert.Equal(t, "none", none.GetStatus())
	assert.Equal(t, e.lic.InstallationID().String(), none.GetInstallationId())
	assert.Empty(t, none.GetLicenseId())
	assert.Nil(t, none.GetExpiresAt())

	token := e.token(t, nil)
	payloadPart, sigPart, _ := strings.Cut(token, ".")
	set, err := e.set(e.as(e.f.OwnerID), token)
	require.NoError(t, err)
	got, err := get(e.as(e.f.OwnerID))
	require.NoError(t, err)
	assert.Equal(t, "lic-1", got.GetLicenseId())
	assert.Equal(t, "valid", got.GetStatus())
	for name, msg := range map[string]*werbotv1.License{"GetLicense": got, "SetLicense": set.Msg.GetLicense()} {
		raw, err := protojson.Marshal(msg)
		require.NoError(t, err)
		if strings.Contains(string(raw), payloadPart) || strings.Contains(string(raw), sigPart) {
			t.Errorf("%s answer carries the token", name)
		}
	}

	for _, id := range []uuid.UUID{e.f.AdminID, e.f.MemberID} {
		_, err = get(e.as(id))
		assertCode(t, err, connect.CodePermissionDenied, "")
	}
	_, err = get(context.Background())
	assertCode(t, err, connect.CodeUnauthenticated, "")
}
