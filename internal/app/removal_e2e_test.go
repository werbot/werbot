//go:build unix

package app

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// leaver is alice with every way in that a member can have, and dana, another owner, who
// takes them away. alice also belongs to a second organization, where she stays.
type leaver struct {
	s           *stack
	org, second uuid.UUID
	alice       uuid.UUID
	dana        *http.Client
	ways        map[string]func() bool
	abroad      func() bool // her browser session in the second organization
	pending     string      // her access request to the resource "pit" that nobody has decided
	live        []uuid.UUID // her open sessions: a shell and a web terminal
	closed      func()      // waits until both have ended at the client
}

func newLeaver(t *testing.T) *leaver {
	t.Helper()
	s, srv, r := remoteStack(t)
	ctx := t.Context()
	x := &leaver{s: s, org: s.orgID(t), second: dbtest.Org(t, s.pool), alice: uuid.MustParse(s.alice)}
	x.dana = clientIn(t, s.sys, x.org, dbtest.User(t, s.pool, x.org, principal.RoleOwner))
	_, err := s.sys.Exec(ctx, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", x.second, x.alice)
	require.NoError(t, err)
	api := func(hc *http.Client) func() bool {
		return func() bool {
			_, err := werbotv1connect.NewResourceServiceClient(hc, s.url).ListAccessibleResources(ctx,
				connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
			return err == nil
		}
	}
	here := clientIn(t, s.sys, x.org, x.alice)
	x.abroad = api(clientIn(t, s.sys, x.second, x.alice))

	home, p := s.cliLogin(t, false)
	s.certReady(t, home, p)
	cert, err := p.Signer(ctx, home)
	require.NoError(t, err)
	run, err := p.ExchangeAgent(ctx, "e2e", "test", "")
	require.NoError(t, err)
	refreshed, q := s.cliLogin(t, false)
	client := r.connect(t)
	assertExec(t, "ok", client.exec(t, "uname"), "uname")

	x.ask(t, here, "box", true)
	x.pending = x.ask(t, here, "pit", false)
	x.ways = map[string]func() bool{
		"browser session":      api(here),
		"CLI sign-in":          api(p.HTTPClient()),
		"refresh of a sign-in": func() bool { return refreshCLI(t, refreshed, q) == nil },
		"SSH key":              func() bool { return s.allowed(t, s.key, "alice+srv") },
		"SSH certificate":      func() bool { return s.allowed(t, cert, "alice+srv") },
		"access grant":         func() bool { return s.allowed(t, s.key, "alice+box") },
		"agent run":            api(run.HTTPClient()),
		"new agent run":        func() bool { _, err := p.ExchangeAgent(ctx, "e2e", "test", ""); return err == nil },
		"MCP client": func() bool {
			res, err := client.cs.CallTool(ctx, &mcp.CallToolParams{Name: "run_status", Arguments: map[string]any{}})
			return err == nil && !res.IsError
		},
	}
	require.Eventually(t, x.ways["access grant"], settle, 100*time.Millisecond)
	shell := s.shell(t, s.key, "alice+srv")
	web := dialWSAs(t, s.url, here, "/api/terminal?resource=srv&cols=100&rows=30")
	web.send("echo hi\r")
	web.expect("echo hi")
	x.live = []uuid.UUID{s.liveSession(t, "ssh", srv), s.liveSession(t, "web", srv)}
	x.closed = func() { closedWithin(t, shell, terminateWithin); web.closeStatus() }
	return x
}

// ask has alice ask for the new resource name, on which only an approval lets her, and dana
// approve it when approved.
func (x *leaver) ask(t *testing.T, alice *http.Client, name string, approved bool) (request string) {
	t.Helper()
	id := x.s.createResource(t, x.s.gatewayID, name, "ssh", x.s.sshConfigOf(t), x.s.target.Password, false)
	requestPolicy(t, signIn(t, x.s.url, "alice@example.com"), name, false, id)
	res, err := werbotv1connect.NewAccessRequestServiceClient(alice, x.s.url).CreateRequest(t.Context(), connect.NewRequest(
		&werbotv1.CreateRequestRequest{ResourceId: id.String(), Duration: durationpb.New(time.Hour), Reason: "deploy"}))
	require.NoError(t, err)
	request = res.Msg.GetRequest().GetId()
	if approved {
		require.NoError(t, x.approve(t, request))
	}
	return request
}

func (x *leaver) approve(t *testing.T, request string) error {
	t.Helper()
	_, err := werbotv1connect.NewAccessRequestServiceClient(x.dana, x.s.url).Approve(t.Context(), connect.NewRequest(&werbotv1.ApproveRequest{Id: request}))
	return err
}

// open are the ways in that let alice in, by name.
func (x *leaver) open() (names []string) {
	for name, in := range x.ways {
		if in() {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// endedSoon waits until every session of alice in the organization has ended, those of her
// agents too, and expects that the shell and the web terminal ended within terminateWithin of since.
func (x *leaver) endedSoon(t *testing.T, since time.Time) {
	t.Helper()
	x.closed()
	for _, id := range x.live {
		ended, reason := x.s.sessionEndOf(t, id)
		assert.Less(t, ended.Sub(since), terminateWithin, reason)
		t.Logf("session ended after %v, %s", ended.Sub(since).Round(time.Millisecond), reason)
	}
	require.Eventually(t, func() bool {
		return x.s.count(t, "SELECT count(*) FROM session WHERE org_id = $1 AND user_id = $2 AND ended_at IS NULL", x.org, x.alice) == 0
	}, 10*time.Second, 50*time.Millisecond)
}

// refer opens a transaction that refers to the membership of alice, as an access request
// does whose vendor has not answered. The second step of a removal waits for it.
func (x *leaver) refer(t *testing.T) (end func()) {
	t.Helper()
	tx, err := x.s.sys.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR KEY SHARE", x.org, x.alice)
	require.NoError(t, err)
	return func() { require.NoError(t, tx.Rollback(context.Background())) }
}

// TestE2ERemovalClosesEveryWayIn: an owner removes alice, and the second step of the removal
// waits all the time. Her open sessions end and every way in is closed before the call gives
// up, and so they stay, also when somebody approves an older request of hers. The same call
// later deletes what is left. In her other organization nothing changes.
func TestE2ERemovalClosesEveryWayIn(t *testing.T) {
	x := newLeaver(t)
	require.Len(t, x.open(), len(x.ways), "control: every way is open: %v", x.open())
	require.True(t, x.abroad(), "control")
	members := werbotv1connect.NewMemberServiceClient(x.dana, x.s.url)
	remove := func() error {
		_, err := members.RemoveMember(t.Context(), connect.NewRequest(&werbotv1.RemoveMemberRequest{UserId: x.alice.String()}))
		return err
	}
	end := x.refer(t)
	answer := make(chan error, 1)
	go func() { answer <- remove() }()
	require.Eventually(t, func() bool {
		return x.s.count(t, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND disabled_reason = 'removed'", x.org, x.alice) == 1
	}, 10*time.Second, 5*time.Millisecond)
	out := time.Now()
	assert.Empty(t, answer, "the second step goes on")
	assert.Empty(t, x.open())
	x.endedSoon(t, out)
	err := <-answer
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorContains(t, err, "the access of the member is closed, but the removal is not finished, try again")

	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(x.approve(t, x.pending)), "who asked is no member any more")
	assert.False(t, x.s.allowed(t, x.s.key, "alice+pit"))
	assert.Empty(t, x.open())
	assert.True(t, x.abroad(), "the other organization")

	end()
	require.NoError(t, remove())
	assert.Empty(t, x.open())
	assert.False(t, x.s.allowed(t, x.s.key, "alice+pit"))
	for _, table := range []string{"membership", "user_session", "cli_session", "access_grant"} {
		assert.Zero(t, x.s.count(t, "SELECT count(*) FROM "+table+" WHERE org_id = $1 AND user_id = $2", x.org, x.alice), table)
	}
	assert.Zero(t, x.s.count(t, "SELECT count(*) FROM agent WHERE org_id = $1 AND sponsor_user_id = $2", x.org, x.alice))
	assert.True(t, x.abroad())
}

// TestE2EEnabledAfterFirstStep: an identity provider closes the access of alice and enables
// her again before the rest has ended. Her key and what her role and teams give work again;
// no sign-in, run or grant of the time before does.
func TestE2EEnabledAfterFirstStep(t *testing.T) {
	x := newLeaver(t)
	require.Len(t, x.open(), len(x.ways), "control: every way is open: %v", x.open())
	svc := x.s.services(t)
	tx := func(fn func(tx pgx.Tx) error) {
		require.NoError(t, dbx.InOrg(t.Context(), x.s.pool, x.org, uuid.Nil, fn))
	}
	tx(func(tx pgx.Tx) error {
		return svc.Identity.CloseAccess(t.Context(), tx, x.org, x.alice, identity.ReasonSCIM, "scim:e2e")
	})
	out := time.Now()
	assert.Empty(t, x.open())
	x.endedSoon(t, out)
	// an approval that was on its way during the first step leaves a grant behind it
	_, err := x.s.sys.Exec(t.Context(), `INSERT INTO access_grant (org_id, user_id, resource_id, expires_at)
		SELECT $1, $2, id, now() + interval '1 hour' FROM resource WHERE org_id = $1 AND name = 'pit'`, x.org, x.alice)
	require.NoError(t, err)
	assert.False(t, x.s.allowed(t, x.s.key, "alice+pit"))

	tx(func(tx pgx.Tx) error { return svc.Identity.Reactivate(t.Context(), tx, x.org, x.alice, "scim:e2e") })
	require.Eventually(t, x.ways["SSH key"], settle, 100*time.Millisecond)
	assert.Equal(t, []string{"SSH key"}, x.open())
	assert.False(t, x.s.allowed(t, x.s.key, "alice+pit"), "the grant of the time between")
	assert.True(t, x.abroad())
}
