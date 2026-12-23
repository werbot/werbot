package orgdomain_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const verifiedEvent = `org_domain.verify {"domain": "acme.example.test"} org_domain user`

func TestVerifyDomain(t *testing.T) {
	s := newStand(t)
	owner := ownerOf(t, s.a)
	d, err := s.svc.Add(owner, "acme.example.test")
	require.NoError(t, err)
	other, err := s.svc.Add(owner, "other.example.test")
	require.NoError(t, err)
	pending := s.rows(t, s.a.ID)

	refuse := func(name string, want error, text string) {
		t.Helper()
		_, err := s.svc.Verify(owner, d.ID)
		require.ErrorIs(t, err, want, name)
		assert.ErrorContains(t, err, text, name)
		assert.Equal(t, pending, s.rows(t, s.a.ID), name)
		assert.NotContains(t, s.events(t, s.a.ID), verifiedEvent, name)
	}
	const missing = "TXT record not found: _werbot-challenge.acme.example.test"
	refuse("no such name", apperr.ErrFailedPrecondition, missing)
	s.dns.publish("acme.example.test")
	refuse("no record", apperr.ErrFailedPrecondition, missing)
	s.dns.publish("acme.example.test", "v=spf1 -all", d.Token, "werbot-verify="+other.Token, "werbot-verify="+d.Token+"x")
	refuse("no record with the token of the domain", apperr.ErrFailedPrecondition, missing)

	s.dns.publish("acme.example.test", "v=spf1 -all", "werbot-verify="+other.Token, "werbot-verify="+d.Token)
	_, err = s.svc.Verify(as(t, s.a.ID, s.a.Member, principal.RoleMember), d.ID)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Equal(t, pending, s.rows(t, s.a.ID))

	s.dns.asked = nil
	got, err := s.svc.Verify(owner, d.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"_werbot-challenge.acme.example.test."}, s.dns.asked, "one rooted name: no search domain applies")
	require.NotNil(t, got.VerifiedAt)
	assert.WithinDuration(t, time.Now(), *got.VerifiedAt, time.Minute)
	assert.Equal(t, got.VerifiedAt, got.CheckedAt)
	assert.Contains(t, s.rows(t, s.a.ID), row{s.a.ID, got})
	assert.Contains(t, s.events(t, s.a.ID), verifiedEvent)

	again, err := s.svc.Verify(owner, d.ID)
	require.NoError(t, err)
	assert.Equal(t, got.VerifiedAt, again.VerifiedAt, "verified since the first check")
	assert.True(t, again.CheckedAt.After(*got.CheckedAt))

	verified := s.rows(t, s.a.ID)
	s.dns.publish("acme.example.test")
	_, err = s.svc.Verify(owner, d.ID)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Equal(t, verified, s.rows(t, s.a.ID), "a failed check leaves a verified domain as it is")
}

// TestVerifyDomainLookup: the lookup runs outside any transaction with a
// deadline of 5 seconds; a failed one is Unavailable without the resolver's
// text; a domain deleted meanwhile is not found.
func TestVerifyDomainLookup(t *testing.T) {
	s := newStand(t)
	owner := ownerOf(t, s.a)
	d, err := s.svc.Add(owner, "acme.example.test")
	require.NoError(t, err)
	s.dns.publish("acme.example.test", "werbot-verify="+d.Token)

	s.dns.before = func(context.Context) error {
		return &net.DNSError{Err: "i/o timeout", Name: "x", Server: "192.0.2.53:53", IsTimeout: true, IsTemporary: true}
	}
	_, err = s.svc.Verify(owner, d.ID)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.ErrorContains(t, err, "dns lookup failed")
	assert.NotContains(t, err.Error(), "192.0.2.53")
	s.dns.before = func(context.Context) error { return context.DeadlineExceeded }
	_, err = s.svc.Verify(owner, d.ID)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.NotContains(t, s.events(t, s.a.ID), verifiedEvent)

	s.dns.before = func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		assert.True(t, ok, "a deadline")
		assert.LessOrEqual(t, time.Until(deadline), 5*time.Second)
		assert.Zero(t, s.pool.Stat().AcquiredConns(), "no transaction is open during the lookup")
		return nil
	}
	_, err = s.svc.Verify(owner, d.ID)
	require.NoError(t, err)

	gone, err := s.svc.Add(owner, "gone.example.test")
	require.NoError(t, err)
	s.dns.publish("gone.example.test", "werbot-verify="+gone.Token)
	s.dns.before = func(context.Context) error { return s.svc.Delete(owner, gone.ID) }
	_, err = s.svc.Verify(owner, gone.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound)

	old, err := s.svc.Add(owner, "again.example.test")
	require.NoError(t, err)
	s.dns.publish("again.example.test", "werbot-verify="+old.Token)
	var added orgdomain.Domain
	s.dns.before = func(context.Context) error {
		require.NoError(t, s.svc.Delete(owner, old.ID))
		added, err = s.svc.Add(owner, "again.example.test")
		return err
	}
	_, err = s.svc.Verify(owner, old.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound, "deleted and added again meanwhile")
	assert.NotEqual(t, old.Token, added.Token, "the old record proves nothing for the new claim")
	assert.Nil(t, added.VerifiedAt)
	assert.Contains(t, s.rows(t, s.a.ID), row{s.a.ID, added}, "the new claim stays pending")
}

// TestVerifyDomainLimit: an organization checks at most 30 domains a minute.
// The next check is refused before it asks DNS; another organization has its
// own count, and an id the organization does not have counts for nobody.
func TestVerifyDomainLimit(t *testing.T) {
	s := newStand(t)
	owner := ownerOf(t, s.a)
	d, err := s.svc.Add(owner, "acme.example.test")
	require.NoError(t, err)
	dbtest.OneRateWindow(t, s.pool)
	for range 30 {
		_, err := s.svc.Verify(owner, s.b.DomainID)
		require.ErrorIs(t, err, apperr.ErrNotFound)
		_, err = s.svc.Verify(owner, uuid.New())
		require.ErrorIs(t, err, apperr.ErrNotFound)
	}
	assert.Empty(t, s.dns.asked, "a foreign or unknown id asks no DNS")

	for i := range 30 {
		_, err := s.svc.Verify(owner, d.ID)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "check %d", i+1)
	}
	assert.Len(t, s.dns.asked, 30)
	s.dns.publish("acme.example.test", "werbot-verify="+d.Token)
	pending := s.rows(t, s.a.ID)
	_, err = s.svc.Verify(owner, d.ID)
	require.ErrorIs(t, err, apperr.ErrResourceExhausted, "the 31st check, with the record in place")
	assert.EqualError(t, err, "too many requests")
	_, err = s.svc.Verify(as(t, s.a.ID, s.a.Admin, principal.RoleAdmin), d.ID)
	require.ErrorIs(t, err, apperr.ErrResourceExhausted, "the count is the organization's")
	assert.Len(t, s.dns.asked, 30, "a refused check asks no DNS")
	assert.Equal(t, pending, s.rows(t, s.a.ID))

	s.dns.publish(s.b.DomainName, "werbot-verify="+s.rows(t, s.b.ID)[0].Token)
	_, err = s.svc.Verify(ownerOf(t, s.b), s.b.DomainID)
	require.NoError(t, err, "another organization has its own count")
}

// TestVerifyDomainClaimedElsewhere: one organization holds a domain
// verified. Another one learns that only after its own TXT check passed, and
// changes nothing for the holder.
func TestVerifyDomainClaimedElsewhere(t *testing.T) {
	s := newStand(t)
	a := ownerOf(t, s.a)
	holder := s.rows(t, s.b.ID)
	claim, err := s.svc.Add(a, s.b.DomainName)
	require.NoError(t, err)
	pending := s.rows(t, s.a.ID)

	s.dns.publish(s.b.DomainName, "werbot-verify="+holder[0].Token)
	_, err = s.svc.Verify(a, claim.ID)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "TXT record not found", "B's record proves nothing for A")

	s.dns.publish(s.b.DomainName, "werbot-verify="+holder[0].Token, "werbot-verify="+claim.Token)
	_, err = s.svc.Verify(a, claim.ID)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "domain already verified by another organization")
	assert.Equal(t, pending, s.rows(t, s.a.ID))
	assert.Equal(t, holder, s.rows(t, s.b.ID))
	assert.Len(t, s.events(t, s.a.ID), 1, "only org_domain.add")

	require.NoError(t, s.svc.Delete(ownerOf(t, s.b), s.b.DomainID))
	_, err = s.svc.Verify(a, claim.ID)
	require.NoError(t, err, "control: the same claim passes once B gives the domain up")
}
