package orgdomain_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// fakeDNS answers TXT lookups from records; a name without records is not
// found; a name in down gets no answer, as from a resolver that fails. before,
// when set, runs inside each lookup and its error is the answer.
type fakeDNS struct {
	records map[string][]string
	down    map[string]bool
	before  func(ctx context.Context) error
	asked   []string
}

func (f *fakeDNS) lookup(ctx context.Context, name string) ([]string, error) {
	f.asked = append(f.asked, name)
	if f.before != nil {
		if err := f.before(ctx); err != nil {
			return nil, err
		}
	}
	if f.down[name] {
		return nil, errors.New("fake resolver: server failure")
	}
	if recs, ok := f.records[name]; ok {
		return recs, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

// fail makes the lookup of the challenge names of domains fail (nil: all work again).
func (f *fakeDNS) fail(domains ...string) {
	f.down = map[string]bool{}
	for _, d := range domains {
		f.down[orgdomain.ChallengePrefix+d+"."] = true
	}
}

// publish makes the challenge name of domain answer records.
func (f *fakeDNS) publish(domain string, records ...string) {
	f.records["_werbot-challenge."+domain+"."] = records
}

// stand is a Service over a database with the organizations a and b, each
// with one verified domain, and a fake resolver.
type stand struct {
	pool, sys *pgxpool.Pool
	svc       *orgdomain.Service
	dns       *fakeDNS
	a, b      dbtest.Tenant
}

func newStand(t *testing.T) *stand {
	t.Helper()
	pool, _ := dbtest.New(t)
	dns := &fakeDNS{records: map[string][]string{}}
	return &stand{pool: pool, sys: dbtest.SystemPool(t, pool), svc: orgdomain.New(pool, dns.lookup), dns: dns,
		a: dbtest.NewTenant(t, pool, "a"), b: dbtest.NewTenant(t, pool, "b")}
}

// fill adds domains to a up to n, the one of the fixture included.
func (s *stand) fill(t *testing.T, n int) {
	t.Helper()
	for i := range n - 1 {
		_, err := s.svc.Add(ownerOf(t, s.a), fmt.Sprintf("d%d.example.test", i))
		require.NoError(t, err)
	}
}

func as(t *testing.T, org, user uuid.UUID, role string) context.Context {
	return principal.With(t.Context(), principal.Principal{OrgID: org, UserID: user, Role: role})
}

func ownerOf(t *testing.T, tn dbtest.Tenant) context.Context {
	return as(t, tn.ID, tn.Owner, principal.RoleOwner)
}

// row is a row of org_domain with its organization.
type row struct {
	OrgID uuid.UUID
	orgdomain.Domain
}

// rows are the domains of org as stored, by name.
func (s *stand) rows(t *testing.T, org uuid.UUID) []row {
	t.Helper()
	rs, err := s.sys.Query(t.Context(), `SELECT org_id, id, domain, token, verified_at, checked_at, missing_since, created_at
		FROM org_domain WHERE org_id = $1 ORDER BY domain`, org)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (row, error) {
		var d row
		return d, r.Scan(&d.OrgID, &d.ID, &d.Domain.Domain, &d.Token, &d.VerifiedAt, &d.CheckedAt, &d.MissingSince, &d.CreatedAt)
	})
	require.NoError(t, err)
	return out
}

// events are the org_domain audit events of org, oldest first: action, data,
// target type and actor kind.
func (s *stand) events(t *testing.T, org uuid.UUID) []string {
	t.Helper()
	rs, err := s.sys.Query(t.Context(), `SELECT action || ' ' || data::text || ' ' || target_type || ' ' || actor_kind FROM audit_event
		WHERE org_id = $1 AND action LIKE 'org_domain.%' ORDER BY created_at, id`, org)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rs, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}
