package orgdomain_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// token is the token of the domains insertDomains adds.
var token = strings.Repeat("t", 43)

// insertDomains adds n verified domains "<prefix>1.example.test" and up to org
// a, checked 2 days before now, and returns their names.
func (s *stand) insertDomains(t *testing.T, prefix string, n int, now time.Time) []string {
	t.Helper()
	_, err := s.sys.Exec(t.Context(), `INSERT INTO org_domain (org_id, domain, token, verified_at, checked_at)
		SELECT $1, $2 || g || '.example.test', $3, $4, $5 FROM generate_series(1, $6::int) g`,
		s.a.ID, prefix, token, now.Add(-30*day), now.Add(-2*day), n)
	require.NoError(t, err)
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s%d.example.test", prefix, i+1)
	}
	return names
}

// during makes the resolver of the stand run what[domain] while it looks the
// domain up, then answer as the fake does.
func (s *stand) during(what map[string]func()) {
	s.svc = orgdomain.New(s.pool, func(ctx context.Context, name string) ([]string, error) {
		recs, err := s.dns.lookup(ctx, name)
		what[strings.TrimSuffix(strings.TrimPrefix(name, orgdomain.ChallengePrefix), ".")]()
		return recs, err
	})
}

// TestCheckRaces: a domain verified again, checked by another run,
// unverified or deleted while its lookup ran keeps that change: the job's
// write never moves a check time back and never ends a newer verification,
// and nothing is logged for it.
func TestCheckRaces(t *testing.T) {
	s := newStand(t)
	now := clock()
	later := now.Add(time.Second)
	s.state(t, s.a.DomainID, now, 2*day, 7*day)
	s.state(t, s.b.DomainID, now, 2*day, 7*day)
	x := s.insertDomains(t, "x", 3, now) // x1 and x2 unverified meanwhile (one found), x3 checked meanwhile
	s.dns.publish(x[1], "werbot-verify="+token)
	s.dns.publish(x[2], "werbot-verify="+token)
	exec := func(sql string, args ...any) {
		_, err := s.sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	s.during(map[string]func(){
		s.a.DomainName: func() { // verified again by hand: a later check, the row of misses ended
			exec(`UPDATE org_domain SET checked_at = $2, missing_since = NULL WHERE id = $1`, s.a.DomainID, later)
		},
		s.b.DomainName: func() { require.NoError(t, s.svc.Delete(ownerOf(t, s.b), s.b.DomainID)) },
		x[0]:           func() { exec(`UPDATE org_domain SET verified_at = NULL WHERE domain = $1`, x[0]) },
		x[1]:           func() { exec(`UPDATE org_domain SET verified_at = NULL WHERE domain = $1`, x[1]) },
		x[2]:           func() { exec(`UPDATE org_domain SET checked_at = $2 WHERE domain = $1`, x[2], later) },
	})

	checked, unverified := s.check(t, now)
	assert.Equal(t, 5, checked)
	assert.Zero(t, unverified)
	byName := map[string]row{}
	for _, r := range s.rows(t, s.a.ID) {
		byName[r.Domain.Domain] = r
	}
	a := byName[s.a.DomainName]
	assert.NotNil(t, a.VerifiedAt, "verified again meanwhile")
	assert.Equal(t, later, *a.CheckedAt)
	assert.Nil(t, a.MissingSince)
	for _, name := range x[:2] {
		assert.Nil(t, byName[name].VerifiedAt, name)
		assert.Equal(t, now.Add(-2*day), *byName[name].CheckedAt, "unverified meanwhile: not marked (%s)", name)
		assert.Nil(t, byName[name].MissingSince, name)
	}
	assert.Equal(t, later, *byName[x[2]].CheckedAt, "checked by another run meanwhile")
	assert.Empty(t, s.rows(t, s.b.ID))
	assert.Empty(t, s.events(t, s.a.ID))
	assert.Equal(t, []string{`org_domain.delete {"domain": "` + s.b.DomainName + `"} org_domain user`}, s.events(t, s.b.ID), "only the owner's delete")
}

// TestCheckDeletedAndAddedAgain: a domain deleted, added again and verified
// while the job looks up the old claim stays as the owner left it, whether the
// old claim's record was there (B) or not (A).
func TestCheckDeletedAndAddedAgain(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, 2*day, 7*day)
	s.state(t, s.b.DomainID, now, 2*day, 7*day)
	old := map[uuid.UUID]row{s.a.ID: s.rows(t, s.a.ID)[0], s.b.ID: s.rows(t, s.b.ID)[0]}
	s.dns.publish(s.b.DomainName, "werbot-verify="+old[s.b.ID].Token)
	fresh := map[uuid.UUID]orgdomain.Domain{}
	owner := s.svc // answers from the fake; s.svc becomes the service of the job below
	again := func(tn dbtest.Tenant) func() {
		return func() {
			ctx := ownerOf(t, tn)
			require.NoError(t, owner.Delete(ctx, old[tn.ID].ID))
			d, err := owner.Add(ctx, old[tn.ID].Domain.Domain)
			require.NoError(t, err)
			s.dns.publish(old[tn.ID].Domain.Domain, "werbot-verify="+old[tn.ID].Token, "werbot-verify="+d.Token)
			fresh[tn.ID], err = owner.Verify(ctx, d.ID)
			require.NoError(t, err)
		}
	}
	s.during(map[string]func(){s.a.DomainName: again(s.a), s.b.DomainName: again(s.b)})

	checked, unverified := s.check(t, now)
	assert.Equal(t, 2, checked)
	assert.Zero(t, unverified)
	for _, org := range []uuid.UUID{s.a.ID, s.b.ID} {
		rows := s.rows(t, org)
		require.Len(t, rows, 1)
		assert.Equal(t, fresh[org], rows[0].Domain, "the new claim as Verify left it")
		assert.NotContains(t, s.events(t, org), unverifyEvent(rows[0].Domain.Domain, "txt_missing"))
	}
}

// TestCheckReachesEveryDomain: names that never answer do not hold the later
// ones back, even when every run is cut short in its third lookup: each run
// goes on with the domains not checked yet, and none is looked up twice.
func TestCheckReachesEveryDomain(t *testing.T) {
	s := newStand(t)
	now := clock()
	silent := s.insertDomains(t, "silent", 9, now)
	healthy := s.insertDomains(t, "zhealthy", 1, now)[0] // the highest id
	s.dns.fail(silent...)
	s.dns.publish(healthy, "werbot-verify="+token)
	s.state(t, s.a.DomainID, now, 0, 0) // fresh: not due
	s.state(t, s.b.DomainID, now, 0, 0)

	runs := 0
	for ; runs < 10; runs++ {
		ctx, cancel := context.WithCancel(t.Context())
		lookups := 0
		s.svc = orgdomain.New(s.pool, func(ctx context.Context, name string) ([]string, error) {
			if lookups++; lookups == 3 {
				defer cancel() // the run ends in its third lookup
			}
			return s.dns.lookup(ctx, name)
		})
		_, _, err := s.svc.Check(ctx, now)
		cancel()
		if err == nil {
			break
		}
		require.ErrorIs(t, err, context.Canceled)
	}
	assert.Equal(t, 4, runs, "10 domains, 2 done a run (the third is cut): four cut runs, the fifth ends")
	assert.Len(t, s.dns.asked, 10+runs, "a cut run repeats only the lookup it was in")
	assert.Len(t, slices.Compact(slices.Sorted(slices.Values(s.dns.asked))), 10)
	for _, r := range s.rows(t, s.a.ID) {
		if r.Domain.Domain == healthy {
			assert.Nil(t, r.MissingSince, "the highest id is reached, and found")
			assert.Equal(t, now, *r.CheckedAt)
		}
	}
}

// TestCheckPagesOnce: more domains than a page, all lookups failing: each
// name is looked up once per run, every row has its miss, and the run ends.
// The control answers them all a day later.
func TestCheckPagesOnce(t *testing.T) {
	s := newStand(t)
	now := clock()
	const n = 501
	names := s.insertDomains(t, "p", n, now)
	s.dns.fail(append(names, s.a.DomainName)...)
	ctx, cancel := context.WithCancel(t.Context()) // a loop that never ends is cut off
	defer cancel()
	s.svc = orgdomain.New(s.pool, func(ctx context.Context, name string) ([]string, error) {
		if len(s.dns.asked) > 2*n {
			cancel()
		}
		return s.dns.lookup(ctx, name)
	})
	s.state(t, s.b.DomainID, now, 0, 0)
	s.state(t, s.a.DomainID, now, 2*day, 0)

	checked, unverified, err := s.svc.Check(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, n+1, checked, "the 501 and A's own domain")
	assert.Zero(t, unverified)
	assert.Len(t, s.dns.asked, n+1)
	assert.Len(t, slices.Compact(slices.Sorted(slices.Values(s.dns.asked))), n+1, "each name once")
	count := func(cond string, at time.Time) (c int) {
		require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT count(*) FROM org_domain WHERE org_id = $1 AND `+cond, s.a.ID, at).Scan(&c))
		return c
	}
	assert.Equal(t, n+1, count(`missing_since = $2 AND checked_at = $2`, now))

	s.dns.fail()
	for _, name := range names {
		s.dns.publish(name, "werbot-verify="+token)
	}
	s.dns.publish(s.a.DomainName, "werbot-verify="+s.rows(t, s.a.ID)[0].Token)
	checked, _ = s.check(t, now.Add(day))
	assert.Equal(t, n+2, checked, "and B's domain, due a day later")
	assert.Equal(t, n+1, count(`missing_since IS NULL AND checked_at = $2`, now.Add(day)), "every record found: the rows of misses end")
}

// TestCheckCanceledChangesNothing: a canceled run (timeout, shutdown) is no
// answer of DNS. A domain 8 days into its row of misses stays verified and
// its row unchanged; the same row in an uncanceled run ends the verification
// (control).
func TestCheckCanceledChangesNothing(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, 2*day, 8*day)
	s.state(t, s.b.DomainID, now, 0, 0)
	before := s.rows(t, s.a.ID)
	s.dns.fail(s.a.DomainName)

	ctx, cancel := context.WithCancel(t.Context())
	s.svc = orgdomain.New(s.pool, func(ctx context.Context, name string) ([]string, error) {
		cancel()
		return s.dns.lookup(ctx, name)
	})
	_, _, err := s.svc.Check(ctx, now)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, before, s.rows(t, s.a.ID))
	assert.Empty(t, s.events(t, s.a.ID))

	s.svc = orgdomain.New(s.pool, s.dns.lookup)
	_, unverified := s.check(t, now)
	assert.Equal(t, 1, unverified, "control: the same row, an uncanceled run")
}

// TestCheckEndsWhenNothingMoves: rows that change under the job and stay due
// do not make it loop for ever.
func TestCheckEndsWhenNothingMoves(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, 2*day, 0)
	s.state(t, s.b.DomainID, now, 2*day, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lookups := 0
	s.svc = orgdomain.New(s.pool, func(ctx context.Context, name string) ([]string, error) {
		if lookups++; lookups > 10 {
			cancel()
		}
		// another run keeps checking: a different time, still due
		_, err := s.sys.Exec(t.Context(), `UPDATE org_domain SET checked_at = checked_at - interval '1 microsecond'`)
		require.NoError(t, err)
		return s.dns.lookup(ctx, name)
	})
	_, _, err := s.svc.Check(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, 2, lookups, "one page, then the run ends")
}
