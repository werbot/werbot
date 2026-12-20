package orgdomain_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const day = 24 * time.Hour

// clock is a whole-microsecond time: what the database keeps of it.
func clock() time.Time { return time.Now().Truncate(time.Microsecond) }

// setState stores the times of domain id; nil is NULL.
func (s *stand) setState(t *testing.T, id uuid.UUID, verified time.Time, checked, missing *time.Time) {
	t.Helper()
	_, err := s.sys.Exec(t.Context(), `UPDATE org_domain SET verified_at = $2, checked_at = $3, missing_since = $4 WHERE id = $1`,
		id, verified, checked, missing)
	require.NoError(t, err)
}

// ago is now minus d, as a pointer: a time of setState.
func ago(now time.Time, d time.Duration) *time.Time {
	at := now.Add(-d)
	return &at
}

// state sets domain id verified 30 days before now, checked checkedAgo
// before now and missing since missingAgo before now (0: not missing).
func (s *stand) state(t *testing.T, id uuid.UUID, now time.Time, checkedAgo, missingAgo time.Duration) {
	t.Helper()
	var missing *time.Time
	if missingAgo > 0 {
		missing = ago(now, missingAgo)
	}
	s.setState(t, id, now.Add(-30*day), ago(now, checkedAgo), missing)
}

// challenge is the name the job asks for domain.
func challenge(domain string) string { return orgdomain.ChallengePrefix + domain + "." }

// check runs the job at now.
func (s *stand) check(t *testing.T, now time.Time) (checked, unverified int) {
	t.Helper()
	checked, unverified, err := s.svc.Check(t.Context(), now)
	require.NoError(t, err)
	return checked, unverified
}

func unverifyEvent(domain, reason string) string {
	return fmt.Sprintf(`org_domain.unverify {"domain": %q, "reason": %q} org_domain system`, domain, reason)
}

// TestCheckKeepsVerified: a domain whose record is in place is looked up
// once; its check time moves to now, a row of misses ends, nothing else changes.
func TestCheckKeepsVerified(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, 2*day, 3*day)
	before := s.rows(t, s.a.ID)[0]
	s.dns.publish(s.a.DomainName, "werbot-verify="+before.Token)

	checked, unverified := s.check(t, now)
	assert.Equal(t, 1, checked)
	assert.Zero(t, unverified)
	assert.Equal(t, []string{"_werbot-challenge." + s.a.DomainName + "."}, s.dns.asked, "one rooted name")
	after := s.rows(t, s.a.ID)[0]
	assert.Equal(t, now, *after.CheckedAt)
	assert.Nil(t, after.MissingSince, "the record is back")
	before.CheckedAt, before.MissingSince = after.CheckedAt, nil
	assert.Equal(t, before, after, "nothing else changes")
	assert.Empty(t, s.events(t, s.a.ID))
}

// TestCheckSkipsFresh: a domain checked less than 24 hours ago is not looked
// up; one checked exactly 24 hours ago is (the control).
func TestCheckSkipsFresh(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, orgdomain.RecheckEvery-time.Microsecond, 0)
	s.state(t, s.b.DomainID, now, orgdomain.RecheckEvery, 0)
	fresh := s.rows(t, s.a.ID)

	checked, unverified := s.check(t, now)
	assert.Equal(t, 1, checked)
	assert.Zero(t, unverified)
	assert.Equal(t, []string{"_werbot-challenge." + s.b.DomainName + "."}, s.dns.asked, "only B's domain is due")
	assert.Equal(t, fresh, s.rows(t, s.a.ID))
}

// TestCheckOldestFirst: a domain never checked goes first, then the oldest check.
func TestCheckOldestFirst(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, 3*day, 0)
	s.state(t, s.b.DomainID, now, 5*day, 0)
	third := dbtestDomain(t, s, "never.example.test", now)
	s.setState(t, third, now.Add(-30*day), nil, nil)

	s.check(t, now)
	assert.Equal(t, []string{"_werbot-challenge.never.example.test.", "_werbot-challenge." + s.b.DomainName + ".",
		"_werbot-challenge." + s.a.DomainName + "."}, s.dns.asked)
}

// dbtestDomain adds a verified domain of org a.
func dbtestDomain(t *testing.T, s *stand, name string, now time.Time) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `INSERT INTO org_domain (org_id, domain, token, verified_at, checked_at)
		VALUES ($1, $2, $3, $4, $4) RETURNING id`, s.a.ID, name, strings.Repeat("t", 43), now.Add(-30*day)).Scan(&id))
	return id
}

// TestCheckMissStartsCount: a miss, of either kind, moves the check time,
// starts the row of misses and keeps the verification; a later miss keeps the
// start of the row.
func TestCheckMissStartsCount(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, 2*day, 0)
	s.state(t, s.b.DomainID, now, 2*day, 0)
	s.dns.fail(s.b.DomainName)
	events := len(s.events(t, s.a.ID))

	checked, unverified := s.check(t, now)
	assert.Equal(t, 2, checked)
	assert.Zero(t, unverified)
	for _, org := range []uuid.UUID{s.a.ID, s.b.ID} {
		r := s.rows(t, org)[0]
		assert.NotNil(t, r.VerifiedAt)
		assert.Equal(t, now, *r.CheckedAt)
		assert.Equal(t, now, *r.MissingSince)
	}
	assert.Len(t, s.events(t, s.a.ID), events)

	next := now.Add(day)
	s.check(t, next)
	r := s.rows(t, s.a.ID)[0]
	assert.Equal(t, next, *r.CheckedAt)
	assert.Equal(t, now, *r.MissingSince, "the row of misses keeps its start")
}

// TestCheckGracePeriod: a domain keeps its verification until 7 days after
// the first miss of a row, then loses it; the log tells why, the row of
// misses ends with it.
func TestCheckGracePeriod(t *testing.T) {
	s := newStand(t)
	now := clock()

	s.state(t, s.a.DomainID, now, 2*day, 7*day-time.Microsecond)
	kept := s.rows(t, s.a.ID)[0]
	checked, unverified := s.check(t, now)
	assert.Equal(t, 1, checked)
	assert.Zero(t, unverified)
	after := s.rows(t, s.a.ID)[0]
	assert.NotNil(t, after.VerifiedAt, "just under 7 days")
	assert.Equal(t, kept.MissingSince, after.MissingSince)
	assert.Empty(t, s.events(t, s.a.ID))

	s.state(t, s.a.DomainID, now, 2*day, 7*day)
	checked, unverified = s.check(t, now)
	assert.Equal(t, 1, checked)
	assert.Equal(t, 1, unverified)
	after = s.rows(t, s.a.ID)[0]
	assert.Nil(t, after.VerifiedAt)
	assert.Nil(t, after.MissingSince)
	assert.Equal(t, now, *after.CheckedAt)
	assert.Equal(t, []string{unverifyEvent(s.a.DomainName, "txt_missing")}, s.events(t, s.a.ID))
	assert.Empty(t, s.events(t, s.b.ID))

	s.dns.asked = nil
	_, unverified = s.check(t, now.Add(day))
	assert.Zero(t, unverified)
	assert.NotContains(t, s.dns.asked, challenge(s.a.DomainName), "a domain that is not verified is not checked")
}

// TestCheckAuditRefusedChangesNothing: the verification ends together with its
// event or not at all. With the event refused by the database the row keeps
// verified_at and missing_since, and Check returns the error; without the
// refusal (control) the same row loses its verification.
func TestCheckAuditRefusedChangesNothing(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, 2*day, 7*day)
	s.state(t, s.b.DomainID, now, 0, 0)
	before := s.rows(t, s.a.ID)
	owner := dbtest.OwnerPool(t, s.pool)
	_, err := owner.Exec(t.Context(), `CREATE FUNCTION refuse_unverify() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit refused'; END $$;
		CREATE TRIGGER refuse_unverify BEFORE INSERT ON audit_event FOR EACH ROW WHEN (NEW.action = 'org_domain.unverify') EXECUTE FUNCTION refuse_unverify()`)
	require.NoError(t, err)

	_, _, err = s.svc.Check(t.Context(), now)
	require.ErrorContains(t, err, "audit refused")
	assert.Equal(t, before, s.rows(t, s.a.ID), "no state change without its event")
	assert.Empty(t, s.events(t, s.a.ID))

	_, err = owner.Exec(t.Context(), `DROP TRIGGER refuse_unverify ON audit_event`)
	require.NoError(t, err)
	_, unverified := s.check(t, now)
	assert.Equal(t, 1, unverified, "control: the same row without the refusal")
	assert.Equal(t, []string{unverifyEvent(s.a.DomainName, "txt_missing")}, s.events(t, s.a.ID))
}

// TestCheckDNSErrorIsNotMissingRecord: an outage counts like a missing record
// for the 7 days, with its own reason in the log; before that neither ends
// the verification.
func TestCheckDNSErrorIsNotMissingRecord(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.dns.fail(s.a.DomainName)

	s.state(t, s.a.DomainID, now, 2*day, 6*day)
	s.state(t, s.b.DomainID, now, 2*day, 6*day)
	_, unverified := s.check(t, now)
	assert.Zero(t, unverified)

	s.state(t, s.a.DomainID, now, 2*day, 7*day)
	s.state(t, s.b.DomainID, now, 2*day, 7*day)
	_, unverified = s.check(t, now)
	assert.Equal(t, 2, unverified)
	assert.Equal(t, []string{unverifyEvent(s.a.DomainName, "dns_unavailable")}, s.events(t, s.a.ID))
	assert.Equal(t, []string{unverifyEvent(s.b.DomainName, "txt_missing")}, s.events(t, s.b.ID))
}

// TestCheckFreesDomain: once the holder loses the verification another
// organization verifies the domain; before, its claim is refused.
func TestCheckFreesDomain(t *testing.T) {
	s := newStand(t)
	now := clock()
	claim, err := s.svc.Add(ownerOf(t, s.b), s.a.DomainName)
	require.NoError(t, err)
	s.dns.publish(s.a.DomainName, "werbot-verify="+claim.Token)
	_, err = s.svc.Verify(ownerOf(t, s.b), claim.ID)
	require.ErrorContains(t, err, "domain already verified by another organization", "control: A holds the domain")

	s.state(t, s.a.DomainID, now, 2*day, 7*day)
	_, unverified := s.check(t, now)
	assert.Equal(t, 1, unverified)
	got, err := s.svc.Verify(ownerOf(t, s.b), claim.ID)
	require.NoError(t, err)
	assert.NotNil(t, got.VerifiedAt)
	assert.Nil(t, s.rows(t, s.a.ID)[0].VerifiedAt)
}

// TestVerifyClearsMissingSince: a check of Verify that finds the record ends a
// row of misses.
func TestVerifyClearsMissingSince(t *testing.T) {
	s := newStand(t)
	now := clock()
	s.state(t, s.a.DomainID, now, 2*day, 3*day)
	s.dns.publish(s.a.DomainName, "werbot-verify="+s.rows(t, s.a.ID)[0].Token)
	got, err := s.svc.Verify(ownerOf(t, s.a), s.a.DomainID)
	require.NoError(t, err)
	assert.Nil(t, got.MissingSince)
	assert.Nil(t, s.rows(t, s.a.ID)[0].MissingSince)
}
