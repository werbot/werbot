package modules

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
	"github.com/werbot/werbot/sdk"
)

const clientAddress = "203.0.113.9"

// orgsRig is sdk.Orgs with a parent a that has the child c, and b with the child d, whose
// rows no test may change (untouched).
type orgsRig struct {
	pool, sys  *pgxpool.Pool
	orgs       sdk.Orgs
	mails      *dbtest.Mails
	limits     *limits.Service // nil: none, as without a source of plans
	a, b, c, d dbtest.Tenant
	ofB, ofD   map[string]int
	waits      func() // during calls it once the call waits
}

// refMails takes the letters about a request too.
type refMails struct{ *dbtest.Mails }

func (q refMails) EnqueueRefTx(ctx context.Context, tx pgx.Tx, to, template string, _ uuid.UUID, data map[string]string) error {
	return q.EnqueueTx(ctx, tx, to, template, data)
}

func newOrgsRig(t *testing.T) *orgsRig {
	t.Helper()
	pool, _ := dbtest.New(t)
	r := &orgsRig{pool: pool, sys: dbtest.SystemPool(t, pool), mails: &dbtest.Mails{},
		a: dbtest.NewTenant(t, pool, "a"), b: dbtest.NewTenant(t, pool, "b")}
	r.c, r.d = dbtest.NewChildTenant(t, pool, r.a.ID, "c"), dbtest.NewChildTenant(t, pool, r.b.ID, "d")
	r.serve(t)
	r.ofB, r.ofD = dbtest.Rows(t, pool, r.b.ID), dbtest.Rows(t, pool, r.d.ID)
	return r
}

// serve makes orgs, sdk.Orgs of a server on the pool.
func (r *orgsRig) serve(t *testing.T) {
	t.Helper()
	svc := identity.New(r.pool, r.mails, identity.Config{Logger: slog.New(slog.DiscardHandler), WebURL: "https://w.example.test"})
	support := supportaccess.New(supportaccess.Config{Pool: r.pool, Identity: svc, Emails: refMails{r.mails}, WebURL: "https://w.example.test", MailDelivery: true})
	r.orgs = keepHost(t, Config{Pool: r.pool, Identity: svc, Support: support, Limits: r.limits}, sdk.Module{Name: "t"}).Orgs()
}

// untouched: b and its child have the rows that they had.
func (r *orgsRig) untouched(t *testing.T) {
	t.Helper()
	assert.Equal(t, r.ofB, dbtest.Rows(t, r.pool, r.b.ID), "rows of B")
	assert.Equal(t, r.ofD, dbtest.Rows(t, r.pool, r.d.ID), "rows of the child of B")
}

func (r *orgsRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := r.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

func (r *orgsRig) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), sql, args...).Scan(&n))
	return n
}

// asUser is the context of a request of user from clientAddress, signed in to tn with role.
func asUser(t *testing.T, tn dbtest.Tenant, user uuid.UUID, role string) context.Context {
	t.Helper()
	var ctx context.Context
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody)
	req.RemoteAddr = clientAddress + ":5000"
	clientip.Middleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).
		ServeHTTP(httptest.NewRecorder(), req)
	return principal.With(ctx, principal.Principal{UserID: user, OrgID: tn.ID, Role: role})
}

func (r *orgsRig) admin(t *testing.T) context.Context {
	t.Helper()
	return asUser(t, r.a, r.a.Admin, principal.RoleAdmin)
}

// orgEvent is an event as the journal of an organization has it, with the address of the
// client.
type orgEvent struct {
	Action, Target, IP string
	Actor              uuid.UUID
	Data               map[string]any
}

// events are the events of org (uuid.Nil: of the installation) that came after since.
func (r *orgsRig) events(t *testing.T, org uuid.UUID, since time.Time) []orgEvent {
	t.Helper()
	rows, err := r.sys.Query(t.Context(), `SELECT action, target_id, coalesce(host(ip), ''), actor_user_id, data FROM audit_event
		WHERE org_id IS NOT DISTINCT FROM nullif($1, '00000000-0000-0000-0000-000000000000'::uuid) AND created_at > $2 ORDER BY id`, org, since)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (e orgEvent, err error) {
		var raw []byte
		if err := row.Scan(&e.Action, &e.Target, &e.IP, &e.Actor, &raw); err != nil {
			return e, err
		}
		return e, json.Unmarshal(raw, &e.Data)
	})
	require.NoError(t, err)
	return out
}

// now is the clock of the database.
func (r *orgsRig) now(t *testing.T) (at time.Time) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT clock_timestamp()").Scan(&at))
	return at
}

// refusal checks that err is a *connect.Error with code and text.
func refusal(t *testing.T, err error, code connect.Code, text, why string) {
	t.Helper()
	var ce *connect.Error
	require.True(t, errors.As(err, &ce), "%s: %v", why, err)
	assert.Equal(t, code, ce.Code(), why)
	assert.Contains(t, ce.Message(), text, why)
}
