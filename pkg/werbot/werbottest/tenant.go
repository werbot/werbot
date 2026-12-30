package werbottest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Tenant is an organization with its owner, admin, member and one object of
// every core kind (NewOrg); its Name is part of the names of its objects.
type Tenant = dbtest.Tenant

// NewOrg inserts a Tenant named "<name>-<8 hex>" in the server's database.
func (s *Server) NewOrg(t testing.TB, name string) Tenant {
	t.Helper()
	return dbtest.NewTenant(t, s.Pool, name)
}

// NewChildOrg is NewOrg for a child of the organization parentID.
func (s *Server) NewChildOrg(t testing.TB, parentID uuid.UUID, name string) Tenant {
	t.Helper()
	return dbtest.NewChildTenant(t, s.Pool, parentID, name)
}

// ClientAs is a client signed in as user of tn: a new browser session whose
// second factor passed now.
func (s *Server) ClientAs(t testing.TB, tn Tenant, user uuid.UUID) *http.Client {
	t.Helper()
	token := rand.Text()
	hash := sha256.Sum256([]byte(token))
	_, err := s.Pool.Exec(context.Background(), `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, mfa_at, idp_bound)
		VALUES ($1, $2, $3, now() + interval '1 day', now(), false)`, hash[:], user, tn.ID)
	require.NoError(t, err)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	jar.SetCookies(u, []*http.Cookie{{Name: "werbot_session", Value: token, Path: "/"}}) //nolint:gosec // a client cookie: attributes are for responses
	return &http.Client{Jar: jar}
}

// AsInstanceAdmin is the context of a request of Server.Client: the owner,
// whom Setup made an instance admin, in the session Setup opened.
func (s *Server) AsInstanceAdmin(t testing.TB) context.Context {
	t.Helper()
	p := principal.Principal{UserID: s.OwnerID, OrgID: s.OrgID, AuthMethod: principal.AuthMethodCookie}
	require.NoError(t, s.Pool.QueryRow(context.Background(), `SELECT s.id, s.mfa_at, m.role, u.instance_admin FROM user_session s
		JOIN membership m USING (org_id, user_id) JOIN users u ON u.id = s.user_id
		WHERE s.user_id = $1 AND s.org_id = $2 ORDER BY s.created_at LIMIT 1`,
		s.OwnerID, s.OrgID).Scan(&p.SessionID, &p.MFAAt, &p.Role, &p.InstanceAdmin))
	require.True(t, p.InstanceAdmin, "the owner is an instance admin")
	return principal.With(context.Background(), p)
}

// BearerAs is a client whose requests carry an access token of user of tn
// for a new CLI session of user; with run (uuid.Nil: none), an agent_run of
// tn, it is the run's agent token.
func (s *Server) BearerAs(t testing.TB, tn Tenant, user, run uuid.UUID) *http.Client {
	t.Helper()
	ctx := context.Background()
	var session uuid.UUID
	require.NoError(t, s.Pool.QueryRow(ctx, `INSERT INTO cli_session (org_id, user_id, client_id, hostname, refresh_hash,
		expires_at, absolute_expires_at, idp_bound) VALUES ($1, $2, $3, 'werbottest', $4, now() + interval '1 day', now() + interval '30 days', false)
		RETURNING id`, tn.ID, user, oauth.ClientCLI, []byte(rand.Text())).Scan(&session))
	now := time.Now()
	claims := map[string]any{"iss": s.URL, "sub": user.String(), "aud": []string{oauth.Audience}, "jti": session.String(),
		"werbot_org": tn.ID.String(), "iat": now.Unix(), "exp": now.Add(oauth.AccessTokenTTL).Unix()}
	if run != uuid.Nil {
		var agent uuid.UUID
		require.NoError(t, s.Pool.QueryRow(ctx, "SELECT agent_id FROM agent_run WHERE id = $1 AND org_id = $2", run, tn.ID).Scan(&agent))
		claims["act"] = map[string]any{"sub": oauth.AgentScopePrefix + agent.String()}
		claims["werbot_run"] = run.String()
	}
	key, err := base64.StdEncoding.DecodeString(s.secretKey)
	require.NoError(t, err)
	box, err := secretbox.New(key, nil)
	require.NoError(t, err)
	keys, err := oauth.LoadKeys(ctx, s.Pool, box, nil)
	require.NoError(t, err)
	token, err := keys.SignJWT(claims)
	require.NoError(t, err)
	return &http.Client{Transport: bearer(token)}
}

// bearer sends every request with its access token.
type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// InOrg is dbx.InOrg for the fakes of Host.InOrg in module tests: fn runs as
// werbot_app in org as user (uuid.Nil: none).
func InOrg(ctx context.Context, pool *pgxpool.Pool, org, user uuid.UUID, fn func(pgx.Tx) error) error {
	return dbx.InOrg(ctx, pool, org, user, fn)
}

// InOrgReadOnly is dbx.InOrgReadOnly for the fakes of Host.InOrgReadOnly:
// InOrg in one read-only repeatable-read transaction (one snapshot).
func InOrgReadOnly(ctx context.Context, pool *pgxpool.Pool, org, user uuid.UUID, fn func(pgx.Tx) error) error {
	return dbx.InOrgReadOnly(ctx, pool, org, user, fn)
}

// System is dbx.System with the module reason for the fakes of Host.System
// in module tests: fn runs as werbot_system and sees every organization.
func System(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return dbx.System(ctx, pool, dbx.ReasonModule, fn)
}
