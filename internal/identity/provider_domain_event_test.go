package identity

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestProviderDomainNoPlan: the rule holds while the source of plans gives no answer.
func TestProviderDomainNoPlan(t *testing.T) {
	s := newDomainStand(t)
	plans := limits.NewPlans(s.svc.logger())
	require.NoError(t, plans.SetSource(noPlans{}))
	s.svc.cfg.PlanLimits = limits.New(plans)
	s.svc.cfg.PlanLimits.SetCloud(func() bool { return true })
	for way, enter := range map[string]func(string) error{"redirect": s.redirect, "scim": s.scim} {
		assert.Equal(t, ErrDomainNotVerified, enter("free@out.example.test"), way)
		assert.NoError(t, enter(way+"@"+domainA), "control: %s", way)
	}
}

// noPlans is a source of plans that is down.
type noPlans struct{}

func (noPlans) Plan(context.Context, uuid.UUID) (sdk.Plan, error) {
	return sdk.Plan{}, errors.New("down")
}

// statements records the SQL a pool runs.
type statements struct {
	mu  sync.Mutex
	sql []string
}

func (r *statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sql = append(r.sql, d.SQL)
	return ctx
}
func (*statements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *statements) take() (out []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out, r.sql = r.sql, nil
	return out
}

// TestProviderDomainStatements: the refusal runs the same statements for every stranger.
func TestProviderDomainStatements(t *testing.T) {
	s := newDomainStand(t)
	strangers, rec := s.strangers(), &statements{}
	cfg := s.svc.pool.Config()
	cfg.ConnConfig.Tracer = rec
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	s.svc.pool = traced
	for way, enter := range map[string]func(string) error{"redirect": s.redirect, "scim": s.scim} {
		require.Equal(t, ErrDomainNotVerified, enter(strangers["free"]), way)
		rec.take() // the first call may prepare more
		require.Equal(t, ErrDomainNotVerified, enter(strangers["free"]), way)
		want := rec.take()
		require.NotEmpty(t, want, way)
		for who, email := range strangers {
			require.Equal(t, ErrDomainNotVerified, enter(email), "%s, %s", way, who)
			assert.Equal(t, want, rec.take(), "%s, %s", way, who)
		}
	}
}

// TestProviderDomainEvent: the journal of A gets the way, the provider and the domain, not
// the address, at most DenialsPerHour times an hour for each way; without it the refusal stands.
func TestProviderDomainEvent(t *testing.T) {
	s := newDomainStand(t)
	require.Equal(t, ErrDomainNotVerified, s.redirect("Free@Out.example.test"))
	var data json.RawMessage
	var actor, row string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT data, actor_kind, a::text FROM audit_event a WHERE action = 'member.create.deny' AND org_id = $1", s.a).
		Scan(&data, &actor, &row))
	assert.JSONEq(t, `{"method":"oidc","idp_id":"`+s.ref.IdPID.String()+`","domain":"out.example.test"}`, string(data))
	assert.Equal(t, "system", actor)
	assert.NotContains(t, row, "free@")

	for range DenialsPerHour + 2 {
		require.Equal(t, ErrDomainNotVerified, s.redirect("other@out.example.test"))
	}
	assert.Equal(t, DenialsPerHour, s.denials(s.a))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(s.client("other@out.example.test")))
	assert.Equal(t, DenialsPerHour+1, s.denials(s.a), "the form counts for itself")
	require.Equal(t, ErrDomainNotVerified, s.scim("other@out.example.test"))
	assert.Equal(t, DenialsPerHour+1, s.denials(s.a), "the module writes the event of SCIM")
	assert.Zero(t, s.denials(s.b))

	s.exec("DELETE FROM rate_limit")
	_, err := dbtest.OwnerPool(t, s.pool).Exec(t.Context(), `CREATE FUNCTION no_denial() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$;
		CREATE TRIGGER no_denial BEFORE INSERT ON audit_event FOR EACH ROW WHEN (NEW.action = 'member.create.deny') EXECUTE FUNCTION no_denial()`)
	require.NoError(t, err)
	assert.Equal(t, ErrDomainNotVerified, s.redirect("other@out.example.test"), "the event fails")
}

// TestProviderDomainOwnInstallation: outside the cloud nothing changes, with one organization or
// two, without a source of plans or with that of a module whose cloud is not licensed: new people
// come in under any domain that nobody else verified.
func TestProviderDomainOwnInstallation(t *testing.T) {
	for name, tt := range map[string]struct {
		orgs   int
		source bool
	}{"one organization": {1, false}, "two": {2, false}, "one, source": {1, true}, "two, source": {2, true}} {
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			if tt.source {
				plans := limits.NewPlans(svc.logger())
				require.NoError(t, plans.SetSource(&limitStand{t: t}))
				svc.cfg.PlanLimits = limits.New(plans)
				svc.cfg.PlanLimits.SetCloud(func() bool { return false })
			}
			a := seedOrg(t, pool, "A")
			ref := signupRef(pool, a, seedProvider(t, pool, a, "corp", true))
			if tt.orgs == 2 {
				b := seedOrg(t, pool, "B")
				verifyDomain(t, pool, b, domainB)
				seedUser(t, pool, b, "olga", principal.RoleMember)
				_, err := extLogin(t, svc, ref, externalIn("sub-1", "olga@example.com"))
				assert.Equal(t, ErrNoAccount, err)
				_, err = extLogin(t, svc, ref, externalIn("sub-1", "new@"+domainB))
				assert.Equal(t, ErrNoAccount, err)
				_, _, err = provision(t, svc, svc.pool, a, ProvisionInput{Email: "new@" + domainB})
				assert.ErrorIs(t, err, apperr.ErrAlreadyExists)
			}
			_, err := extLogin(t, svc, ref, externalIn("sub-2", "carol@out.example.test"))
			require.NoError(t, err)
			_, created, err := provision(t, svc, svc.pool, a, ProvisionInput{Email: "dave@out.example.test"})
			require.NoError(t, err)
			assert.True(t, created)
			nowhere := seedUser(t, pool, a, "nowhere", principal.RoleMember)
			setEmailVerified(t, pool, nowhere)
			_, err = pool.Exec(t.Context(), "DELETE FROM membership WHERE user_id = $1", nowhere)
			require.NoError(t, err)
			_, created, err = provision(t, svc, svc.pool, a, ProvisionInput{Email: "nowhere@example.com"})
			require.NoError(t, err, "SCIM links an account without an organization")
			assert.False(t, created)
			assert.Zero(t, count(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'member.create.deny'"))
		})
	}
}

// TestProviderDomainEventEach: the refusals of A take nothing from the limit of B, and who hangs
// up right after the refusal leaves the event all the same.
func TestProviderDomainEventEach(t *testing.T) {
	s := newDomainStand(t)
	for range DenialsPerHour + 1 {
		require.Equal(t, ErrDomainNotVerified, s.redirect("free@out.example.test"))
	}
	require.Equal(t, DenialsPerHour, s.denials(s.a))
	refB := signupRef(s.pool, s.b, seedProvider(t, s.pool, s.b, "corp", true))
	_, err := extLogin(t, s.svc, refB, externalIn("sub-free", "free@out.example.test"))
	require.Equal(t, ErrDomainNotVerified, err)
	assert.Equal(t, 1, s.denials(s.b))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Equal(t, ErrDomainNotVerified, s.svc.externalRefused(ctx, refB, externalIn("sub-free", "free@out.example.test"), ErrDomainNotVerified))
	assert.Equal(t, 2, s.denials(s.b))
}
