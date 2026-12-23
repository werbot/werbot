package access_test

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// fakeChannels records the channel events and the transaction of each.
type fakeChannels struct {
	mu    sync.Mutex
	evs   []access.ChannelEvent
	txids []int64
}

func (c *fakeChannels) EnqueueTx(ctx context.Context, tx pgx.Tx, ev access.ChannelEvent) error {
	var id int64
	if err := tx.QueryRow(ctx, "SELECT txid_current()").Scan(&id); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evs, c.txids = append(c.evs, ev), append(c.txids, id)
	return nil
}

// take returns the events so far, recipients sorted, and forgets them.
func (c *fakeChannels) take() []access.ChannelEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.evs
	for _, ev := range out {
		slices.SortFunc(ev.Recipients, func(x, y uuid.UUID) int { return bytes.Compare(x[:], y[:]) })
	}
	c.evs, c.txids = nil, nil
	return out
}

// sortedIDs sorts us as take does.
func sortedIDs(us ...uuid.UUID) []uuid.UUID {
	slices.SortFunc(us, func(x, y uuid.UUID) int { return bytes.Compare(x[:], y[:]) })
	return us
}

// event is the channel event of kind about approval a at step, for to.
func event(kind string, a access.Approval, step int, to ...uuid.UUID) access.ChannelEvent {
	return access.ChannelEvent{Kind: kind, OrgID: a.OrgID, ApprovalID: a.ID, Step: step, Recipients: to}
}

// channelEnv is a Service with fake channels and the manual policy prod on
// the fixture resource (owner and admin approve).
type channelEnv struct {
	svc    *access.Service
	pool   *pgxpool.Pool
	f      dbtest.Fixture
	ch     *fakeChannels
	policy uuid.UUID
}

func newChannelEnv(t *testing.T) channelEnv {
	t.Helper()
	_, pool, f, q, set := newTestService(t)
	ch := &fakeChannels{}
	svc := access.New(pool, q, set, access.Config{WebURL: "https://werbot.test", Channels: ch,
		Plans: &fakePlans{query: map[uuid.UUID]bool{}, hidden: map[uuid.UUID]bool{}}})
	pol := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	return channelEnv{svc, pool, f, ch, pol}
}

func TestChannelEventOnCreate(t *testing.T) {
	e := newChannelEnv(t)
	a := pending(t, e.svc, e.f, e.f.MemberID)
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, a, 0, sortedIDs(e.f.OwnerID, e.f.AdminID)...)}, e.ch.take(),
		"the members the access_request mail goes to")

	cmd, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	require.NoError(t, err)
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, cmd, 0, sortedIDs(e.f.OwnerID, e.f.AdminID)...)}, e.ch.take(), "a command")
	in := commandInput(e.f)
	in.AgentRunID = agentRunOf(t, e.pool, e.f, e.f.MemberID, "a1")
	first, err := e.svc.RequestCommandApproval(bg, in)
	require.NoError(t, err)
	require.Len(t, e.ch.take(), 1, "positive control: an agent's new command")
	again, err := e.svc.RequestCommandApproval(bg, in)
	require.NoError(t, err)
	require.Equal(t, first.ID, again.ID)
	assert.Empty(t, e.ch.take(), "an agent's reused pending command")

	plan := e.plan(t)
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, plan, 0, sortedIDs(e.f.OwnerID, e.f.AdminID)...)}, e.ch.take(), "a plan")

	setPolicy(t, e.pool, e.policy, "mode = 'auto'")
	auto, err := e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x"})
	require.NoError(t, err)
	require.Equal(t, access.StatusApproved, auto.Status)
	assert.Empty(t, e.ch.take(), "auto approval")

	setPolicy(t, e.pool, e.policy, "break_glass = true")
	bg1, err := e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &e.f.ResourceID,
		Reason: "incident", BreakGlass: true})
	require.NoError(t, err)
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyBreakGlass, bg1, 0, sortedIDs(e.f.OwnerID, e.f.AdminID)...)}, e.ch.take())
}

func TestChannelEventOnVote(t *testing.T) {
	e := newChannelEnv(t)
	a := pending(t, e.svc, e.f, e.f.MemberID)
	e.ch.take()
	_, err := e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, true, "ok")
	require.NoError(t, err)
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, a, 0)}, e.ch.take(), "approved: no one to ping")

	d := pending(t, e.svc, e.f, e.f.MemberID)
	e.ch.take()
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), d.ID, false, "no")
	require.NoError(t, err)
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, d, 0), event(sdk.NotifyDenial, d, 0, e.f.MemberID)}, e.ch.take(),
		"denied: the requester is told")

	rule := &testRule{name: "steps", evaluate: func(_ sdk.Approval, _ json.RawMessage, votes []sdk.Vote) (sdk.Evaluation, error) {
		if len(votes) == 0 {
			return sdk.Evaluation{Status: sdk.ApprovalPending, Notify: []uuid.UUID{e.f.AdminID}}, nil
		}
		return sdk.Evaluation{Status: sdk.ApprovalPending, Step: 1, Notify: []uuid.UUID{e.f.OtherMemberID}}, nil
	}}
	e.svc.AddRule(rule, func() bool { return true })
	setPolicy(t, e.pool, e.policy, "rule = 'steps'")
	r := pending(t, e.svc, e.f, e.f.MemberID)
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, r, 0, e.f.AdminID)}, e.ch.take(), "the rule's first step")
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), r.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, r, 1, e.f.OtherMemberID)}, e.ch.take(), "the next step")
}

func TestChannelEventOnExpireCancel(t *testing.T) {
	e := newChannelEnv(t)
	a := pending(t, e.svc, e.f, e.f.MemberID)
	cmd, err := e.svc.RequestCommandApproval(bg, commandInput(e.f))
	require.NoError(t, err)
	c := pending(t, e.svc, e.f, e.f.MemberID)
	e.ch.take()
	_, err = e.pool.Exec(bg, "UPDATE approval SET expires_at = now() - interval '1 second' WHERE id = ANY($1)", []uuid.UUID{a.ID, cmd.ID})
	require.NoError(t, err)
	n, err := e.svc.Expire(bg)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	assert.ElementsMatch(t, []access.ChannelEvent{event(sdk.NotifyApproval, a, 0), event(sdk.NotifyDenial, a, 0, e.f.MemberID),
		event(sdk.NotifyApproval, cmd, 0)}, e.ch.take(), "only the access request tells its requester")

	require.NoError(t, e.svc.Cancel(bg, e.f.Principal(e.f.MemberID), c.ID))
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, c, 0)}, e.ch.take(), "a cancel pings no one")
}

func TestChannelEventOnDeprovision(t *testing.T) {
	e := newChannelEnv(t)
	a := pending(t, e.svc, e.f, e.f.MemberID)
	pending(t, e.svc, e.f, e.f.OtherMemberID)
	e.ch.take()
	var txid int64
	require.NoError(t, dbx.InOrg(bg, e.pool, e.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		if err := tx.QueryRow(bg, "SELECT txid_current()").Scan(&txid); err != nil {
			return err
		}
		return e.svc.RevokeMemberAccess(bg, tx, e.f.OrgID, e.f.MemberID)
	}))
	e.ch.mu.Lock()
	txids := slices.Clone(e.ch.txids)
	e.ch.mu.Unlock()
	assert.Equal(t, []access.ChannelEvent{event(sdk.NotifyApproval, a, 0)}, e.ch.take(), "only the member's pending request, no one pinged")
	assert.Equal(t, []int64{txid}, txids, "queued in the deprovisioning transaction")
}

// names are the login of the member and the name of the fixture resource.
func (e channelEnv) names(t *testing.T) (login, resource string) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, "SELECT login FROM users WHERE id = $1", e.f.MemberID).Scan(&login))
	require.NoError(t, e.pool.QueryRow(bg, "SELECT name FROM resource WHERE id = $1", e.f.ResourceID).Scan(&resource))
	return login, resource
}

// plan proposes a pending plan of two steps on the fixture resource for a
// run of an agent of the member.
func (e channelEnv) plan(t *testing.T) access.Approval {
	t.Helper()
	agent := dbtest.Agent(t, e.pool, e.f.OrgID, e.f.MemberID, "planner")
	run := dbtest.AgentRun(t, e.pool, e.f.OrgID, agent, 100, 4)
	p := e.f.Principal(e.f.MemberID)
	p.AgentID, p.RunID = &agent, &run
	a, err := e.svc.ProposePlan(bg, p, access.PlanInput{Reason: "deploy", Steps: planSteps("web", "make deploy", "web", "make test")})
	require.NoError(t, err)
	require.Equal(t, access.StatusPending, a.Status)
	return a
}

func TestChannelViewText(t *testing.T) {
	e := newChannelEnv(t)
	setPolicy(t, e.pool, e.policy, "chat_approve = true")
	login, res := e.names(t)
	a, err := e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &e.f.ResourceID,
		Duration: 2 * time.Hour, Reason: "deploy"})
	require.NoError(t, err)
	v, err := e.svc.ChannelView(bg, e.f.OrgID, a.ID, sdk.NotifyApproval)
	require.NoError(t, err)
	assert.Equal(t, access.ChannelView{Approval: v.Approval, ChatApprove: true, Title: "Access request",
		Text: login + " requests access to " + res + " for 2h. Reason: deploy", URL: "https://werbot.test/requests?id=" + a.ID.String()}, v)
	assert.Equal(t, []any{a.ID, sdk.ApprovalPending, 0}, []any{v.Approval.ID, v.Approval.Status, v.Approval.Step})
	setPolicy(t, e.pool, e.policy, "chat_approve = false")
	v, err = e.svc.ChannelView(bg, e.f.OrgID, a.ID, sdk.NotifyApproval)
	require.NoError(t, err)
	assert.False(t, v.ChatApprove, "the current policies decide")

	_, err = e.svc.Decide(bg, e.f.Principal(e.f.AdminID), a.ID, false, "not now")
	require.NoError(t, err)
	v, err = e.svc.ChannelView(bg, e.f.OrgID, a.ID, sdk.NotifyDenial)
	require.NoError(t, err)
	assert.Equal(t, []string{"Request denied", "Your request for " + res + " was denied. not now", sdk.ApprovalDenied},
		[]string{v.Title, v.Text, v.Approval.Status})

	long := strings.Repeat("é", 600)
	a, err = e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: long})
	require.NoError(t, err)
	v, err = e.svc.ChannelView(bg, e.f.OrgID, a.ID, sdk.NotifyApproval)
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(v.Text, "Reason: "+strings.Repeat("é", 500)+"… (cut, open the request)"), "the reason is cut to 500 characters and says so")

	setPolicy(t, e.pool, e.policy, "break_glass = true")
	a, err = e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &e.f.ResourceID,
		Reason: "incident", BreakGlass: true})
	require.NoError(t, err)
	v, err = e.svc.ChannelView(bg, e.f.OrgID, a.ID, sdk.NotifyBreakGlass)
	require.NoError(t, err)
	assert.Equal(t, []string{"Break-glass access", login + " took break-glass access to " + res + " for 1h. Reason: incident"},
		[]string{v.Title, v.Text})

	v, err = e.svc.ChannelView(bg, e.f.OrgID, e.plan(t).ID, sdk.NotifyApproval)
	require.NoError(t, err)
	assert.Equal(t, []string{"Plan approval", login + " wants to run a plan of 2 steps on " + res}, []string{v.Title, v.Text})
}

// The command reaches a channel masked with the resource's secrets and the
// known patterns, then cut to 500 characters, which the text says.
func TestChannelViewCommandMasked(t *testing.T) {
	x := newExplainEnv(t)
	x.secrets[x.f.ResourceID] = [][]byte{[]byte("hunter2")}
	cmd := "echo hunter2 AKIAABCDEFGHIJKLMNOP " + strings.Repeat("x", 2000)
	a := x.ask(t, cmd)
	v, err := x.svc.ChannelView(bg, x.f.OrgID, a.ID, sdk.NotifyApproval)
	require.NoError(t, err)
	assert.Equal(t, "Command approval", v.Title)
	assert.NotContains(t, v.Text, "hunter2")
	assert.NotContains(t, v.Text, "AKIAABCDEFGHIJKLMNOP")
	var res string
	require.NoError(t, x.pool.QueryRow(bg, "SELECT name FROM resource WHERE id = $1", x.f.ResourceID).Scan(&res))
	masked := []rune("echo [masked] [masked] " + strings.Repeat("x", 2000))
	assert.True(t, strings.HasSuffix(v.Text, " wants to run on "+res+": "+string(masked[:500])+"… (cut, open the request)"), v.Text)
}
