package oidclogin

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
)

// TestRecheckAllBatches: the IdP refuses more people of one organization than a batch has.
// One run asks for each once, drops the tokens and writes an event for each.
func TestRecheckAllBatches(t *testing.T) {
	s := newStand(t)
	const people = 2*RecheckBatch + 50
	s.staleLinks(s.idp.ID, people, 2*time.Hour) // the IdP does not know their tokens
	bob := s.linked(2 * time.Hour)
	asked, op := new(atomic.Int32), s.op.Client().Transport
	s.cfg.HTTPClient = &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/token") {
			asked.Add(1)
		}
		return op.RoundTrip(r)
	})}

	require.NoError(t, Recheck(t.Context(), s.store, s.svc, s.cfg))
	assert.EqualValues(t, people+1, asked.Load())
	var events, tokens int
	require.NoError(t, s.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM audit_event WHERE action = 'idp.recheck.revoke'),
		(SELECT count(*) FROM user_idp_link WHERE refresh_ciphertext IS NOT NULL)`).Scan(&events, &tokens))
	assert.Equal(t, []int{people, 1}, []int{events, tokens})
	cookies, reason := s.sessions(bob)
	assert.Equal(t, []any{1, ""}, []any{cookies, reason}, "control: bob is known")
}

// TestRecheckDownGivesBack: only the person whom an unreachable IdP was asked about counts as
// checked. The next run asks about the others, before all who are due by their age.
func TestRecheckDownGivesBack(t *testing.T) {
	s := newStand(t)
	s.staleLinks(s.idp.ID, 30, 2*time.Hour)
	s.op.SetDown(true)
	require.NoError(t, Recheck(t.Context(), s.store, s.svc, s.cfg))
	var first int
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM user_idp_link WHERE last_checked_at < now() - interval '1 day'").Scan(&first))
	assert.Equal(t, 29, first)
}

// TestStaleLinksAfterOrgWithoutKey: a whole batch of an organization that lost its key does not
// hide the links that come after it.
func TestStaleLinksAfterOrgWithoutKey(t *testing.T) {
	s := newStand(t)
	b := s.second()
	b.signsIn("sub-carol", "carol@example.net")
	s.staleLinks(s.idp.ID, 7, 3*time.Hour)
	s.exec("UPDATE user_idp_link SET last_checked_at = now() - interval '2 hours' WHERE org_id = $1", b.org)
	s.exec("DELETE FROM org_key WHERE org_id = $1", s.org)
	s.keys.ForgetAll()

	links, err := s.store.StaleLinks(t.Context(), RecheckAfter, 3)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	require.Len(t, links, 1)
	assert.Equal(t, "sub-carol", links[0].Subject)
	links, err = s.store.StaleLinks(t.Context(), RecheckAfter, 3)
	require.NoError(t, err)
	assert.Empty(t, links)
}
