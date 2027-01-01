package access_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestApprovalHookSeesAllMatchedPolicies: the hook of a new access request
// gets every matching policy by name (an auto policy is not skipped), the
// ticket, reason, title, URL and, once approved, the end of its grants.
func TestApprovalHookSeesAllMatchedPolicies(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	_, err := pool.Exec(bg, "UPDATE users SET login = 'alice' WHERE id = $1", f.MemberID)
	require.NoError(t, err)
	db := dbtest.Resource(t, pool, f.OrgID, "db", map[string]string{"env": "prod"})
	b := f.ApprovalPolicy(t, pool, "b-auto", access.ModeAuto, onResource(db), allUsers, noOne)
	a := f.ApprovalPolicy(t, pool, "a-auto", access.ModeAuto, onResource(db), allUsers, noOne)
	h, _ := hookOn(svc)

	got, err := svc.CreateRequest(bg, f.Principal(f.MemberID),
		access.CreateRequestInput{ResourceID: &db, Reason: "deploy", Ticket: "OPS-12", Duration: time.Hour})
	require.NoError(t, err)
	calls := h.got()
	require.Len(t, calls, 1)
	c := calls[0]
	assert.Equal(t, "access", c.Kind)
	assert.Equal(t, sdk.ApprovalApproved, c.Status)
	assert.Equal(t, "OPS-12", c.Ticket)
	assert.Equal(t, "deploy", c.Reason)
	assert.Equal(t, []uuid.UUID{a, b}, c.PolicyIDs, "every matching policy, by name")
	assert.Equal(t, "alice requests access to db", c.Title)
	assert.Equal(t, "https://werbot.test/activity/requests?id="+got.ID.String(), c.URL)
	require.NotNil(t, c.GrantsUntil)
	assert.WithinDuration(t, time.Now().Add(time.Hour), *c.GrantsUntil, 5*time.Second)

	f.ApprovalPolicy(t, pool, "c-manual", access.ModeManual, `{"labels": {"env": "prod"}}`, allUsers, noOne)
	_, err = svc.CreateRequest(bg, f.Principal(f.MemberID),
		access.CreateRequestInput{Selector: map[string]string{"env": "prod"}, Reason: "x"})
	require.NoError(t, err)
	calls = h.got()
	require.Len(t, calls, 1)
	assert.Equal(t, sdk.ApprovalPending, calls[0].Status)
	assert.Equal(t, "alice requests access to env=prod", calls[0].Title)
	assert.Len(t, calls[0].PolicyIDs, 3, "a manual policy among auto ones")
	assert.Nil(t, calls[0].GrantsUntil, "a pending request has no grants")
	assert.Empty(t, calls[0].Ticket)
}

// outbox is a mail and channel queue that writes into the caller's
// transaction, so a rolled back creation leaves no row.
type outbox struct{ pool *pgxpool.Pool }

func newOutbox(t *testing.T, pool *pgxpool.Pool) outbox {
	t.Helper()
	_, err := dbtest.OwnerPool(t, pool).Exec(bg, "CREATE TABLE test_outbox (kind text NOT NULL)")
	require.NoError(t, err)
	return outbox{pool}
}

func (o outbox) EnqueueTx(ctx context.Context, tx pgx.Tx, _, template string, _ map[string]string) error {
	_, err := tx.Exec(ctx, "INSERT INTO test_outbox (kind) VALUES ($1)", "mail:"+template)
	return err
}

func (o outbox) count(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, o.pool.QueryRow(bg, "SELECT count(*) FROM test_outbox").Scan(&n))
	return n
}

type outboxChannels struct{ outbox }

func (o outboxChannels) EnqueueTx(ctx context.Context, tx pgx.Tx, ev access.ChannelEvent) error {
	_, err := tx.Exec(ctx, "INSERT INTO test_outbox (kind) VALUES ($1)", "channel:"+ev.Kind)
	return err
}

// creationRows counts approvals, grants and audit events.
func creationRows(t *testing.T, pool *pgxpool.Pool) (n [3]int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(bg, `SELECT (SELECT count(*) FROM approval), (SELECT count(*) FROM access_grant),
		(SELECT count(*) FROM audit_event)`).Scan(&n[0], &n[1], &n[2]))
	return n
}

// TestApprovalHookErrorAbortsCreate: a hook refusal reaches the client with
// its code and text, and the creation leaves nothing behind: no approval,
// grant, audit event, mail or channel event (auto, manual, break-glass).
func TestApprovalHookErrorAbortsCreate(t *testing.T) {
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	f := dbtest.Seed(t, pool)
	o := newOutbox(t, pool)
	set := &fakeSettings{access.Settings{GrantDefaultTTL: 8 * time.Hour, GrantMaxTTL: 24 * time.Hour, RequestPendingTTL: time.Hour}}
	svc := access.New(app, o, set, access.Config{WebURL: "https://werbot.test", Channels: outboxChannels{o}})
	auto := dbtest.Resource(t, pool, f.OrgID, "auto", nil)
	f.ApprovalPolicy(t, pool, "manual", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	pol := f.ApprovalPolicy(t, pool, "glass", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	setPolicy(t, pool, pol, "break_glass = true")
	f.ApprovalPolicy(t, pool, "auto", access.ModeAuto, onResource(auto), allUsers, noOne)
	rpc := access.NewAccessRequestHandler(svc)
	h, _ := hookOn(svc)
	cases := map[string]struct {
		req    *werbotv1.CreateRequestRequest
		queues bool // the creation queues a mail or a channel event
	}{
		"manual":      {&werbotv1.CreateRequestRequest{ResourceId: f.ResourceID.String(), Reason: "x"}, true},
		"auto":        {&werbotv1.CreateRequestRequest{ResourceId: auto.String(), Reason: "x"}, false},
		"break-glass": {&werbotv1.CreateRequestRequest{ResourceId: f.ResourceID.String(), Reason: "x", BreakGlass: true}, true},
	}
	for name, c := range cases {
		req := c.req
		t.Run(name, func(t *testing.T) {
			h.set(nil)
			before, mails := creationRows(t, pool), o.count(t)
			_, err := rpc.CreateRequest(as(f, f.MemberID), connect.NewRequest(req))
			require.NoError(t, err, "positive control: created without a refusal")
			require.NotEqual(t, before, creationRows(t, pool))
			require.Equal(t, c.queues, o.count(t) > mails, "positive control: mail or channel event queued")

			h.set(func(context.Context, pgx.Tx, sdk.Approval) error {
				return connect.NewError(connect.CodeUnavailable, errors.New("ticket system unavailable"))
			})
			before, mails = creationRows(t, pool), o.count(t)
			_, err = rpc.CreateRequest(as(f, f.MemberID), connect.NewRequest(req))
			assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
			assert.EqualError(t, err, "unavailable: ticket system unavailable")
			assert.Equal(t, before, creationRows(t, pool), "no approval, grant or audit event")
			assert.Equal(t, mails, o.count(t), "no mail or channel event")
		})
	}
}

// TestApprovalHookErrorPassThrough: only a *connect.Error with code
// InvalidArgument, FailedPrecondition or Unavailable reaches the client as
// it is; another code, a plain error or a panic stays approval hook failed.
func TestApprovalHookErrorPassThrough(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	rpc := access.NewAccessRequestHandler(svc)
	h, _ := hookOn(svc)
	create := func() error {
		_, err := rpc.CreateRequest(as(f, f.MemberID), connect.NewRequest(&werbotv1.CreateRequestRequest{ResourceId: f.ResourceID.String(), Reason: "x"}))
		return err
	}
	refuse := func(err error) func(context.Context, pgx.Tx, sdk.Approval) error {
		return func(context.Context, pgx.Tx, sdk.Approval) error { return err }
	}
	require.NoError(t, create(), "positive control: no refusal")

	for _, code := range []connect.Code{connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeUnavailable} {
		h.set(refuse(connect.NewError(code, errors.New("ticket refusal"))))
		err := create()
		assert.Equal(t, code, connect.CodeOf(err), code.String())
		assert.ErrorContains(t, err, "ticket refusal", code.String())
	}
	masked := map[string]func(context.Context, pgx.Tx, sdk.Approval) error{
		"other code":        refuse(connect.NewError(connect.CodeInternal, errors.New("ticket refusal"))),
		"permission denied": refuse(connect.NewError(connect.CodePermissionDenied, errors.New("ticket refusal"))),
		"plain error":       refuse(errors.New("ticket refusal")),
		"panic": func(context.Context, pgx.Tx, sdk.Approval) error {
			panic(connect.NewError(connect.CodeUnavailable, errors.New("ticket refusal")))
		},
	}
	for name, fn := range masked {
		h.set(fn)
		err := create()
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), name)
		assert.ErrorContains(t, err, "approval hook failed", name)
		assert.NotContains(t, err.Error(), "ticket refusal", name)
	}
}
