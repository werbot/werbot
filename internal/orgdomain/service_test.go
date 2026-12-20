package orgdomain_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestAddDomain(t *testing.T) {
	s := newStand(t)
	owner := ownerOf(t, s.a)

	d, err := s.svc.Add(owner, " Acme.Example.Test. ")
	require.NoError(t, err)
	assert.Equal(t, "acme.example.test", d.Domain)
	assert.Regexp(t, tokenRE, d.Token)
	assert.Nil(t, d.VerifiedAt, "an added domain is not verified")
	assert.Nil(t, d.CheckedAt)
	assert.Empty(t, s.dns.asked, "adding asks no DNS")
	assert.Equal(t, []string{`org_domain.add {"domain": "acme.example.test"} org_domain user`}, s.events(t, s.a.ID))
	stored := s.rows(t, s.a.ID)
	require.Len(t, stored, 2, "the domain of the fixture and the new one")
	assert.Contains(t, stored, row{s.a.ID, d})

	second, err := s.svc.Add(as(t, s.a.ID, s.a.Admin, principal.RoleAdmin), "second.example.test")
	require.NoError(t, err, "an admin adds too")
	assert.NotEqual(t, d.Token, second.Token)

	before := s.rows(t, s.a.ID)
	for name, c := range map[string]struct {
		user, role, domain string
		want               error
		text               string
	}{
		"again":            {role: principal.RoleOwner, domain: "acme.example.test", want: apperr.ErrAlreadyExists},
		"again with a dot": {role: principal.RoleOwner, domain: "acme.example.test.", want: apperr.ErrAlreadyExists},
		"public":           {role: principal.RoleOwner, domain: "gmail.com", want: apperr.ErrInvalidArgument, text: "public email domain"},
		"member":           {role: principal.RoleMember, domain: "third.example.test", want: apperr.ErrPermissionDenied},
	} {
		_, err := s.svc.Add(as(t, s.a.ID, s.a.Owner, c.role), c.domain)
		require.ErrorIs(t, err, c.want, name)
		assert.ErrorContains(t, err, c.text, name)
	}
	_, err = s.svc.Add(t.Context(), "third.example.test")
	require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	assert.Equal(t, before, s.rows(t, s.a.ID), "a refused add writes nothing")
	assert.Len(t, s.events(t, s.a.ID), 2)
}

// TestAddDomainLimit: an organization holds at most 20 domains; another
// organization has its own 20.
func TestAddDomainLimit(t *testing.T) {
	s := newStand(t)
	owner := ownerOf(t, s.a)
	s.fill(t, 20)
	_, err := s.svc.Add(owner, "more.example.test")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "domain limit reached (20)")
	assert.Len(t, s.rows(t, s.a.ID), 20)
	_, err = s.svc.Add(ownerOf(t, s.b), "more.example.test")
	require.NoError(t, err)
	require.NoError(t, s.svc.Delete(owner, s.a.DomainID))
	_, err = s.svc.Add(owner, "more.example.test")
	require.NoError(t, err, "a deleted domain makes room")
}

// TestAddDomainLimitConcurrent: of two adds at once only one becomes the 20th
// domain. A table lock holds the inserts back until both adds wait.
func TestAddDomainLimitConcurrent(t *testing.T) {
	s := newStand(t)
	s.fill(t, 19)
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "LOCK TABLE org_domain IN SHARE MODE")
	require.NoError(t, err)

	errs := make(chan error, 2)
	for _, d := range []string{"one.example.test", "two.example.test"} {
		go func() {
			_, err := s.svc.Add(ownerOf(t, s.a), d)
			errs <- err
		}()
	}
	require.Eventually(t, func() bool {
		var waiting int
		err := s.sys.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks
			WHERE NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting)
		return err == nil && waiting == 2
	}, 10*time.Second, 10*time.Millisecond, "both adds wait")
	require.NoError(t, tx.Commit(t.Context()))

	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, apperr.ErrFailedPrecondition)
	assert.Len(t, s.rows(t, s.a.ID), 20)
}

func TestListAndDeleteDomain(t *testing.T) {
	s := newStand(t)
	owner, member := ownerOf(t, s.a), as(t, s.a.ID, s.a.Member, principal.RoleMember)
	d, err := s.svc.Add(owner, "zz.example.test")
	require.NoError(t, err)

	list, err := s.svc.List(owner)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, s.a.DomainName, list[0].Domain, "by name")
	assert.NotNil(t, list[0].VerifiedAt)
	assert.Equal(t, d, list[1])
	_, err = s.svc.List(member)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)

	require.ErrorIs(t, s.svc.Delete(member, d.ID), apperr.ErrPermissionDenied)
	assert.Len(t, s.rows(t, s.a.ID), 2)
	require.NoError(t, s.svc.Delete(owner, d.ID))
	assert.Len(t, s.rows(t, s.a.ID), 1)
	require.ErrorIs(t, s.svc.Delete(owner, d.ID), apperr.ErrNotFound)
	assert.Equal(t, []string{`org_domain.add {"domain": "zz.example.test"} org_domain user`,
		`org_domain.delete {"domain": "zz.example.test"} org_domain user`}, s.events(t, s.a.ID))
}

// TestDomainIsolation: with the id of a domain of B, A gets NotFound and B
// keeps it; A sees only its own domains, and a pending claim of A on B's
// domain changes nothing for B.
func TestDomainIsolation(t *testing.T) {
	s := newStand(t)
	a, b := ownerOf(t, s.a), ownerOf(t, s.b)
	before := s.rows(t, s.b.ID)
	s.dns.publish(s.b.DomainName, "werbot-verify="+before[0].Token)

	claim, err := s.svc.Add(a, s.b.DomainName)
	require.NoError(t, err, "a claim is allowed and does not tell who holds the domain")
	assert.Nil(t, claim.VerifiedAt)
	list, err := s.svc.List(a)
	require.NoError(t, err)
	require.Len(t, list, 2)
	for _, d := range list {
		assert.NotEqual(t, s.b.DomainID, d.ID)
		assert.NotEqual(t, before[0].Token, d.Token)
	}

	_, err = s.svc.Verify(a, s.b.DomainID)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Empty(t, s.dns.asked, "no lookup for a domain of another organization")
	require.ErrorIs(t, s.svc.Delete(a, s.b.DomainID), apperr.ErrNotFound)
	assert.Equal(t, before, s.rows(t, s.b.ID))
	assert.Empty(t, s.events(t, s.b.ID))

	list, err = s.svc.List(b)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, before[0].Domain, list[0])
	_, err = s.svc.Verify(b, s.b.DomainID)
	require.NoError(t, err, "B verifies its domain again while A claims it")
	require.NoError(t, s.svc.Delete(b, s.b.DomainID))
}
