package oidclogin

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// inactiveConnector is an ldap connector that hands out link once and
// reports its user inactive.
type inactiveConnector struct {
	sdk.AuthConnector // the calls a recheck makes are overridden
	link              []sdk.ExternalLink
}

func (*inactiveConnector) Kind() string { return "ldap" }

func (c *inactiveConnector) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	out := c.link
	c.link = nil
	return out, nil
}

func (*inactiveConnector) Recheck(context.Context, uuid.UUID, string) (sdk.RecheckResult, error) {
	return sdk.RecheckResult{Active: false}, nil
}

// failingStaleLinks is a store whose StaleLinks fails.
type failingStaleLinks struct{ IdPStore }

func (failingStaleLinks) StaleLinks(context.Context, time.Duration, int) ([]Link, error) {
	return nil, errors.New("store down")
}

func TestRecheckJobRunsBoth(t *testing.T) {
	work := func(s *stand, store IdPStore, carol uuid.UUID) error {
		conns := identity.NewConnectors()
		require.NoError(t, conns.Add(&inactiveConnector{link: []sdk.ExternalLink{{Ref: sdk.IdPRef{OrgID: s.org, IdPID: uuid.New()},
			UserID: carol, Subject: "sub-carol"}}}))
		svc := identity.New(s.app, &dbtest.Mails{}, identity.Config{WebURL: s.srv.URL, Box: s.box, Keys: s.keys, Connectors: conns})
		noop := func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil }
		svc.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: noop, EndAgentRuns: noop,
			TerminateSessions: func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID, string) (int, int, error) { return 0, 0, nil }})
		return (&recheckWorker{store: store, svc: svc, cfg: s.cfg}).Work(context.Background(), nil)
	}
	carolSessions := func(s *stand, carol uuid.UUID) int {
		var n int
		require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM user_session WHERE user_id = $1", carol).Scan(&n))
		return n
	}

	s := newStand(t)
	bob := s.linked(2 * time.Hour)
	s.op.Disable("sub-bob")
	carol := dbtest.User(t, s.pool, s.org, "member")
	s.exec("INSERT INTO user_session (token_hash, user_id, org_id, expires_at) VALUES ('\\x02', $1, $2, now() + interval '1 day')", carol, s.org)
	require.NoError(t, work(s, s.store, carol))
	cookies, _ := s.sessions(bob)
	assert.Zero(t, cookies, "the OIDC link is revoked")
	assert.Zero(t, carolSessions(s, carol), "the connector link is revoked")

	s = newStand(t)
	carol = dbtest.User(t, s.pool, s.org, "member")
	s.exec("INSERT INTO user_session (token_hash, user_id, org_id, expires_at) VALUES ('\\x02', $1, $2, now() + interval '1 day')", carol, s.org)
	assert.Error(t, work(s, failingStaleLinks{s.store}, carol), "the OIDC part's error is the job's")
	assert.Zero(t, carolSessions(s, carol), "the connector links are checked all the same")
}

// askedConnector is an inactiveConnector that tells when it is asked.
type askedConnector struct {
	inactiveConnector
	asked chan struct{}
}

func (c *askedConnector) Recheck(context.Context, uuid.UUID, string) (sdk.RecheckResult, error) {
	close(c.asked)
	return sdk.RecheckResult{}, errors.New("directory unavailable")
}

// TestRecheckJobBeside: the links of the connectors do not wait for a slow OIDC provider,
// which answers here once the connector was asked.
func TestRecheckJobBeside(t *testing.T) {
	s := newStand(t)
	s.linked(2 * time.Hour)
	before, _ := s.linkState()
	conn := &askedConnector{inactiveConnector{link: []sdk.ExternalLink{{Ref: sdk.IdPRef{OrgID: s.org, IdPID: uuid.New()}, Subject: "sub-carol"}}}, make(chan struct{})}
	conns, op := identity.NewConnectors(), s.op.Client().Transport
	require.NoError(t, conns.Add(conn))
	svc := identity.New(s.app, &dbtest.Mails{}, identity.Config{WebURL: s.srv.URL, Box: s.box, Keys: s.keys, Connectors: conns})
	s.cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second, Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-conn.asked:
			return op.RoundTrip(r)
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})}
	require.NoError(t, (&recheckWorker{store: s.store, svc: svc, cfg: s.cfg}).Work(t.Context(), nil))
	after, _ := s.linkState()
	assert.NotEqual(t, before, after, "the provider took the token")
}

func TestRecheckJobTimeout(t *testing.T) {
	timeout := (&recheckWorker{}).Timeout(nil)
	assert.Equal(t, 5*time.Minute, timeout, "River's 1 min default would cut the connector part short")
	assert.Less(t, timeout, RecheckInterval, "a run ends before the next one starts")
}
