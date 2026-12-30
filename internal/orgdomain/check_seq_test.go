package orgdomain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orgdomain"
)

// TestCheckWeekOfflineKeepsVerified: the 7 days count from the first miss,
// not from the last find. After a week without runs one failed lookup starts
// the row; it does not end the verification.
func TestCheckWeekOfflineKeepsVerified(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.setState(t, s.a.DomainID, now.Add(-30*day), ago(now, 8*day), nil)
	s.dns.fail(s.a.DomainName)

	_, unverified := s.check(t, now)
	assert.Zero(t, unverified)
	r := s.rows(t, s.a.ID)[0]
	assert.NotNil(t, r.VerifiedAt)
	assert.Equal(t, now, *r.MissingSince)
	assert.Empty(t, s.events(t, s.a.ID))

	_, unverified = s.check(t, now.Add(day))
	assert.Zero(t, unverified, "a second miss a day later: still 6 days to go")
	assert.NotNil(t, s.rows(t, s.a.ID)[0].VerifiedAt)

	_, unverified = s.check(t, now.Add(7*day))
	assert.Equal(t, 1, unverified, "control: 7 days after the first miss")
	assert.Nil(t, s.rows(t, s.a.ID)[0].VerifiedAt)
}

// TestCheckSevenDaysOfMisses: daily misses end the verification on the 8th
// run, 7 days after the first one; a find in between starts the count again.
func TestCheckSevenDaysOfMisses(t *testing.T) {
	run := func(t *testing.T, findOnDay int) (lostOnDay int) {
		s := newStand(t)
		base := clock()
		_, err := s.sys.Exec(t.Context(), `DELETE FROM org_domain WHERE id = $1`, s.b.DomainID)
		require.NoError(t, err)
		s.state(t, s.a.DomainID, base, day, 0)
		token := s.rows(t, s.a.ID)[0].Token
		for d := range 20 {
			s.dns.records = map[string][]string{}
			if d == findOnDay {
				s.dns.publish(s.a.DomainName, "werbot-verify="+token)
			}
			if _, unverified := s.check(t, base.Add(time.Duration(d)*day)); unverified > 0 {
				assert.Nil(t, s.rows(t, s.a.ID)[0].VerifiedAt)
				return d
			}
			require.NotNil(t, s.rows(t, s.a.ID)[0].VerifiedAt, "day %d", d)
		}
		return -1
	}
	assert.Equal(t, 7, run(t, -1), "misses from the first day")
	assert.Equal(t, 11, run(t, 3), "a find on day 3 ends the row; the next one starts on day 4")
}

// TestCheckDailyWithJitter: hourly runs that start a little early or late
// check every domain every day: the gap between two checks of a domain is at
// least 24 hours and at most 25.
func TestCheckDailyWithJitter(t *testing.T) {
	s := newStand(t)
	base := clock()
	s.state(t, s.a.DomainID, base, day, 0)
	s.state(t, s.b.DomainID, base, day, 0)
	jitter := []time.Duration{-300 * time.Millisecond, 0, 40 * time.Millisecond, -50 * time.Millisecond, 700 * time.Millisecond}
	last := map[string]time.Time{}
	for h := range 96 {
		now := base.Add(time.Duration(h)*time.Hour + jitter[h%len(jitter)])
		s.dns.asked = nil
		s.check(t, now)
		for _, name := range s.dns.asked {
			if prev, ok := last[name]; ok {
				gap := now.Sub(prev)
				assert.GreaterOrEqual(t, gap, orgdomain.RecheckEvery, "%s at hour %d", name, h)
				assert.LessOrEqual(t, gap, orgdomain.RecheckEvery+time.Hour+time.Second, "%s at hour %d", name, h)
			}
			last[name] = now
		}
	}
	assert.Len(t, last, 2)
}
