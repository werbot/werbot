package modules

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// Answers of a fakeChannel.
const (
	answerOK = iota
	answerError
	answerPanic
)

// fakeChannel hands each notification it is told to got, or fails as
// answer says.
type fakeChannel struct {
	stubChannel
	answer atomic.Int32
	got    chan sdk.Notification
}

func (c *fakeChannel) Notify(_ context.Context, n sdk.Notification) (string, error) {
	switch c.answer.Load() {
	case answerError:
		return "", errors.New("unavailable")
	case answerPanic:
		panic("channel bug")
	}
	c.got <- n
	return "ref", nil
}

// chanEnv serves the channel a of module a (features chatops and oncall;
// the channel needs chatops) on a started River client, with a pending
// access request of the member that admins approve from chat.
type chanEnv struct {
	pool   *pgxpool.Pool
	sys    *pgxpool.Pool // werbot_system: test SQL
	f      dbtest.Fixture
	acc    *access.Service
	host   *Host
	client *river.Client[pgx.Tx]
	reg    *metrics.Registry
	ch     *fakeChannel
	grant  atomic.Pointer[grants]
	a      access.Approval
}

func startChannels(t *testing.T, g grants) *chanEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	e := &chanEnv{pool: pool, sys: dbtest.SystemPool(t, pool), f: dbtest.Seed(t, pool), reg: metrics.NewRegistry(),
		ch: &fakeChannel{stubChannel: stubChannel{"a", sdk.FeatureChatOps}, got: make(chan sdk.Notification, 4)}}
	e.grant.Store(&g)
	e.acc = access.New(pool, &dbtest.Mails{}, fixedSettings{}, access.Config{WebURL: "https://werbot.test"})
	logger := slog.New(slog.DiscardHandler)
	mod := channelModule("a", nil, e.ch)
	mod.Features = append(mod.Features, sdk.FeatureOnCall)
	e.host = New(Config{Pool: pool, Logger: logger, Mutating: map[string]bool{}, Access: e.acc, Metrics: e.reg,
		Grant: func(f string) (bool, bool) { return e.grant.Load().fn(f) }, Subscribe: func(string, string, func(context.Context, string)) {}},
		[]sdk.Module{mod})
	workers := river.NewWorkers()
	require.NoError(t, e.host.Init(t.Context(), http.NewServeMux(), workers))
	var err error
	e.client, err = jobs.NewClient(pool, workers, nil, logger)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, e.client.Start(context.WithoutCancel(ctx)))
	t.Cleanup(func() { cancel(); _ = e.client.Stop(context.Background()) })
	require.NoError(t, e.host.Start(ctx, e.client))

	pol := e.f.ApprovalPolicy(t, pool, "prod", access.ModeManual, `{"resource_ids": ["`+e.f.ResourceID.String()+`"]}`, `{"all_users": true}`, `{}`)
	_, err = e.sys.Exec(t.Context(), "UPDATE approval_policy SET chat_approve = true WHERE id = $1", pol)
	require.NoError(t, err)
	e.a, err = e.acc.CreateRequest(t.Context(), e.f.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &e.f.ResourceID,
		Duration: time.Hour, Reason: "deploy"})
	require.NoError(t, err)
	return e
}

// notification is the approval notification of e.a for the admin, sent at step 0.
func (e *chanEnv) notification() sdk.Notification {
	return sdk.Notification{OrgID: e.f.OrgID, Kind: sdk.NotifyApproval, Recipients: []uuid.UUID{e.f.AdminID},
		Title: "x", Text: "y", Approval: &sdk.Approval{ID: e.a.ID, OrgID: e.f.OrgID}}
}

// enqueue is EnqueueChannels of n in a committed transaction.
func (e *chanEnv) enqueue(t *testing.T, h *Host, n sdk.Notification) {
	t.Helper()
	require.NoError(t, pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error { return h.EnqueueChannels(t.Context(), tx, n) }))
}

// insert queues args for the channel module directly and returns the job id.
func (e *chanEnv) insert(t *testing.T, args NotifyChannelArgs) int64 {
	t.Helper()
	res, err := e.client.Insert(t.Context(), args, &river.InsertOpts{Queue: "ee_a", MaxAttempts: notifyAttempts})
	require.NoError(t, err)
	return res.Job.ID
}

// state waits for job id to reach state. The limit only ends the wait: two
// attempts need several round trips to a database that can stand still.
func (e *chanEnv) state(t *testing.T, id int64, state string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		var s string
		require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT state FROM river_job WHERE id = $1", id).Scan(&s))
		return s == state
	}, 15*time.Second, 50*time.Millisecond, "job %d %s", id, state)
}

// received is the next notification the channel got within 5 s.
func (e *chanEnv) received(t *testing.T) sdk.Notification {
	t.Helper()
	select {
	case n := <-e.ch.got:
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("no notification within 5s")
		return sdk.Notification{}
	}
}

// counted asserts within 5 s that the registry counts a notification of
// channel a with result.
func (e *chanEnv) counted(t *testing.T, result string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		rec := httptest.NewRecorder()
		e.reg.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
		body, err := io.ReadAll(rec.Body)
		return err == nil && strings.Contains(string(body), `werbot_channel_notify_total{channel="a",result="`+result+`"} `)
	}, 5*time.Second, 50*time.Millisecond, result)
}

var chatops = grants{sdk.FeatureChatOps: {Enforce: true, Configure: true}}

func TestEnqueueChannelsGrant(t *testing.T) {
	e := startChannels(t, chatops)
	e.enqueue(t, e.host, e.notification())
	var queue, approval, title, text string
	var attempts int
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT queue, max_attempts, args->>'approval_id', args->'n'->>'Title',
		args->'n'->>'Text' FROM river_job WHERE kind = 'notify.channel'`).Scan(&queue, &attempts, &approval, &title, &text))
	assert.Equal(t, []any{"ee_a", notifyAttempts, e.a.ID.String()}, []any{queue, attempts, approval})
	assert.Empty(t, title+text, "an approval's job keeps no text")

	e.grant.Store(&grants{sdk.FeatureOnCall: {Enforce: true}})
	e.enqueue(t, e.host, e.notification())
	empty := New(Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}}, nil)
	e.enqueue(t, empty, e.notification())
	var n int
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT count(*) FROM river_job WHERE kind = 'notify.channel'`).Scan(&n))
	assert.Equal(t, 1, n, "no job for a channel without its feature, none without channels")
}

// TestNotifyChannelWorkerRefreshes: the worker sends what the approval is
// when it runs; a job of a step no longer pending pings no one.
func TestNotifyChannelWorkerRefreshes(t *testing.T) {
	e := startChannels(t, chatops)
	e.enqueue(t, e.host, e.notification())
	n := e.received(t)
	require.NotNil(t, n.Approval)
	assert.Equal(t, []any{sdk.NotifyApproval, sdk.ApprovalPending, e.a.ID, []uuid.UUID{e.f.AdminID}, true,
		"https://werbot.test/activity/requests?id=" + e.a.ID.String(), "Access request"},
		[]any{n.Kind, n.Status, n.Approval.ID, n.Recipients, n.ChatApprove, n.URL, n.Title})
	assert.Contains(t, n.Text, "Reason: deploy", "the text of the approval, not of the job")
	e.counted(t, "ok")

	_, err := e.acc.Decide(t.Context(), e.f.Principal(e.f.AdminID), e.a.ID, true, "")
	require.NoError(t, err)
	e.enqueue(t, e.host, e.notification())
	n = e.received(t)
	assert.Equal(t, sdk.ApprovalApproved, n.Status)
	assert.Equal(t, sdk.ApprovalApproved, n.Approval.Status)
	assert.Nil(t, n.Recipients, "a decided approval pings no one")
}

// TestNotifyChannelWorkerStaleStep: a job of a step the approval has left
// pings no one while the approval is still pending.
func TestNotifyChannelWorkerStaleStep(t *testing.T) {
	e := startChannels(t, chatops)
	_, err := e.sys.Exec(t.Context(), "UPDATE approval SET step = 1 WHERE id = $1", e.a.ID)
	require.NoError(t, err)
	for _, c := range []struct {
		step int
		to   []uuid.UUID
	}{{1, []uuid.UUID{e.f.AdminID}}, {0, nil}} { // positive control first: the current step
		e.insert(t, NotifyChannelArgs{Channel: "a", N: e.notification(), ApprovalID: &e.a.ID, Step: c.step})
		n := e.received(t)
		assert.Equal(t, []any{sdk.ApprovalPending, 1, c.to}, []any{n.Status, n.Approval.Step, n.Recipients}, "job of step %d", c.step)
	}
}

func TestNotifyChannelWorkerDropsUnlicensed(t *testing.T) {
	e := startChannels(t, grants{sdk.FeatureOnCall: {Enforce: true}}) // the module runs, the channel's feature is off
	id := e.insert(t, NotifyChannelArgs{Channel: "a", N: e.notification(), ApprovalID: &e.a.ID})
	e.state(t, id, "completed")
	assert.Empty(t, e.ch.got, "Notify not called")
	e.counted(t, "dropped")
}

func TestNotifyChannelWorkerRetries(t *testing.T) {
	e := startChannels(t, chatops)
	e.ch.answer.Store(answerError)
	id := e.insert(t, NotifyChannelArgs{Channel: "a", N: e.notification(), ApprovalID: &e.a.ID})
	e.state(t, id, "retryable")
	e.counted(t, "error")

	gone := e.insert(t, NotifyChannelArgs{Channel: "gone", N: e.notification(), ApprovalID: &e.a.ID})
	e.state(t, gone, "cancelled")

	none := uuid.New()
	e.state(t, e.insert(t, NotifyChannelArgs{Channel: "a", N: e.notification(), ApprovalID: &none}), "cancelled")
	e.counted(t, "dropped")

	// Any other ChannelView error is retried: a command without masking configured.
	cmd, err := e.acc.RequestCommandApproval(t.Context(), access.CommandApprovalInput{OrgID: e.f.OrgID, UserID: e.f.MemberID,
		ResourceID: e.f.ResourceID, InstanceID: e.f.InstanceID, Command: "echo x"})
	require.NoError(t, err)
	e.state(t, e.insert(t, NotifyChannelArgs{Channel: "a", N: e.notification(), ApprovalID: &cmd.ID}), "retryable")
}

func TestNotifyChannelWorkerPanics(t *testing.T) {
	e := startChannels(t, chatops)
	e.ch.answer.Store(answerPanic)
	id := e.insert(t, NotifyChannelArgs{Channel: "a", N: e.notification(), ApprovalID: &e.a.ID})
	e.state(t, id, "retryable")
	var msg string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT errors[1]->>'error' FROM river_job WHERE id = $1", id).Scan(&msg))
	assert.Equal(t, `approval channel "a" panicked: channel bug`, msg)

	e.ch.answer.Store(answerOK)
	e.enqueue(t, e.host, e.notification())
	assert.Equal(t, e.a.ID, e.received(t).Approval.ID, "the worker goes on")
}

// TestInitReservesNotifyChannel: notify.channel is a core job kind, so a
// module that adds a worker of it fails Init, not River's panic.
func TestInitReservesNotifyChannel(t *testing.T) {
	mod := func(kind string) []sdk.Module {
		return []sdk.Module{{Name: "notify", Init: func(_ context.Context, h sdk.Host) error {
			h.Jobs().AddWorker(kind, func(context.Context, json.RawMessage) error { return nil })
			return nil
		}}}
	}
	cfg := Config{Grant: grants{}.fn, Mutating: map[string]bool{}}
	require.NoError(t, New(cfg, mod("notify.sync")).Init(t.Context(), http.NewServeMux(), river.NewWorkers()), "positive control: a free kind")
	err := New(cfg, mod("notify.channel")).Init(t.Context(), http.NewServeMux(), river.NewWorkers())
	assert.EqualError(t, err, `module "notify": init: sdk: job kind "notify.channel" is the core's`)
}
