package tunnel

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// An exec or stream ticket of an agent run answers with its kind, run,
// command, target and tool call, and with the run as agent of the sponsor;
// a terminal ticket has kind "terminal" and no agent, an observe ticket no kind.
func TestAuthenticateUserInternalTicket(t *testing.T) {
	b, rt := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	run, agentID, call := uuid.New(), uuid.New(), uuid.New()
	sponsor := User{ID: uuid.New(), Login: "alice", Agent: &AgentRef{AgentID: agentID, RunID: run,
		Limits: AgentLimits{MaxRows: 100, MaxQueries: 5, MaxResultBytes: 1 << 20, StatementTimeout: 3 * time.Second}}}
	exec, stream := uuid.New(), uuid.New()
	ip := netip.MustParseAddr("203.0.113.7")
	rt.set(func(r *realtimeFake) {
		r.user = sponsor
		r.tickets[exec] = WebTicket{Mode: "exec", Resource: "db", Command: "uname", AgentRunID: &run, ToolCallID: &call, ClientIP: ip}
		r.tickets[stream] = WebTicket{Mode: "stream", Resource: "db", Target: "db:5432", AgentRunID: &run, ClientIP: ip}
	})
	agent := &gatewayv1.AgentInfo{AgentId: agentID.String(), RunId: run.String(), SponsorUserId: sponsor.ID.String(),
		Limits: &gatewayv1.AgentLimits{MaxRows: 100, MaxQueries: 5, MaxResultBytes: 1 << 20, StatementTimeoutMs: 3000}}

	m, err := webAuth(g, exec.String())
	want := &gatewayv1.AuthenticateUserResponse{UserId: sponsor.ID.String(), Login: "alice", TeamIds: []string{}, Country: "DE", Agent: agent,
		Web: &gatewayv1.WebTicket{Mode: "exec", Kind: "exec", Resource: "db", Command: "uname", AgentRunId: run.String(),
			ToolCallId: call.String(), ClientIp: "203.0.113.7"}}
	if err != nil || !proto.Equal(m, want) {
		t.Fatalf("exec ticket: %v, %v; want %v", m, err, want)
	}
	m, err = webAuth(g, stream.String())
	want.Web = &gatewayv1.WebTicket{Mode: "stream", Kind: "stream", Resource: "db", Target: "db:5432", AgentRunId: run.String(), ClientIp: "203.0.113.7"}
	if err != nil || !proto.Equal(m, want) {
		t.Fatalf("stream ticket: %v, %v; want %v", m, err, want)
	}
}

// A ticket whose agent does not match is not found: an exec or stream ticket
// needs the agent of exactly its run, a terminal or observe ticket no agent.
func TestAuthenticateUserTicketAgentMismatch(t *testing.T) {
	b, rt := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	run, session := uuid.New(), uuid.New()
	person := User{ID: uuid.New(), Login: "alice"}
	ofRun := func(id uuid.UUID) User { u := person; u.Agent = &AgentRef{AgentID: uuid.New(), RunID: id}; return u }
	for name, c := range map[string]struct {
		u  User
		wt WebTicket
	}{
		"exec without agent":      {person, WebTicket{Mode: "exec", Resource: "db", Command: "id", AgentRunID: &run}},
		"stream without agent":    {person, WebTicket{Mode: "stream", Resource: "db", AgentRunID: &run}},
		"exec of another run":     {ofRun(uuid.New()), WebTicket{Mode: "exec", Resource: "db", Command: "id", AgentRunID: &run}},
		"exec without run":        {ofRun(run), WebTicket{Mode: "exec", Resource: "db", Command: "id"}},
		"terminal with agent":     {ofRun(run), WebTicket{Mode: "web", Resource: "db"}},
		"observe with agent":      {ofRun(run), WebTicket{Mode: "observe", SessionID: &session}},
		"terminal with a run":     {person, WebTicket{Mode: "web", Resource: "db", AgentRunID: &run}},
		"unknown mode with a run": {ofRun(run), WebTicket{Mode: "shell", Resource: "db", AgentRunID: &run}},
	} {
		ticket := uuid.New()
		rt.set(func(r *realtimeFake) { r.user, r.tickets[ticket] = c.u, c.wt })
		_, err := webAuth(g, ticket.String())
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("%s: %v, want not found", name, err)
		}
	}
}

// A moderate ticket is answered only without an agent or run, with mode
// "moderate", its session and no pipeline kind.
func TestTicketAgentModerate(t *testing.T) {
	b, rt := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	run, session := uuid.New(), uuid.New()
	person := User{ID: uuid.New(), Login: "bob"}
	agent := person
	agent.Agent = &AgentRef{AgentID: uuid.New(), RunID: run}
	kind, ok := ticketKinds["moderate"]
	if !ok || kind != "" {
		t.Fatalf("ticketKinds[moderate] = %q, %v; want \"\", true", kind, ok)
	}

	ticket := uuid.New()
	rt.set(func(r *realtimeFake) {
		r.user, r.tickets[ticket] = person, WebTicket{Mode: "moderate", SessionID: &session}
	})
	m, err := webAuth(g, ticket.String())
	want := &gatewayv1.WebTicket{Mode: "moderate", SessionId: session.String()}
	if err != nil || !proto.Equal(m.GetWeb(), want) {
		t.Fatalf("moderate ticket: %v, %v; want %v", m, err, want)
	}
	for name, c := range map[string]struct {
		u  User
		wt WebTicket
	}{
		"with an agent": {agent, WebTicket{Mode: "moderate", SessionID: &session}},
		"with a run":    {person, WebTicket{Mode: "moderate", SessionID: &session, AgentRunID: &run}},
	} {
		ticket := uuid.New()
		rt.set(func(r *realtimeFake) { r.user, r.tickets[ticket] = c.u, c.wt })
		if _, err := webAuth(g, ticket.String()); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("%s: %v, want not found", name, err)
		}
	}
}

func webAuth(g *gw, ticket string) (*gatewayv1.AuthenticateUserResponse, error) {
	resp, err := g.client.AuthenticateUser(ctx, connect.NewRequest(&gatewayv1.AuthenticateUserRequest{
		By: &gatewayv1.AuthenticateUserRequest_WebTicket{WebTicket: ticket}, ClientIp: "10.0.0.1"}))
	if err != nil {
		return nil, err
	}
	if resp.Msg.GetAuthenticatedAt() == nil {
		return nil, errors.New("no authenticated_at")
	}
	resp.Msg.AuthenticatedAt = nil // the time of the call: TestAuthenticatedAtRoundTrip
	return resp.Msg, nil
}

// A relay ticket of the calling instance is not a web ticket: AuthenticateUser
// answers it as not found, while a web ticket of the same user resolves.
func TestAuthenticateUserRejectsRelayTicket(t *testing.T) {
	b, rt := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	alice := User{ID: uuid.New(), Login: "alice"}
	web, relay, ip := uuid.New(), uuid.New(), netip.MustParseAddr("203.0.113.7")
	rt.set(func(r *realtimeFake) {
		r.user = alice
		r.tickets[web] = WebTicket{Mode: "web", Resource: "db", ClientIP: ip}
		r.tickets[relay] = WebTicket{Mode: "relay", ClientIP: ip}
	})
	if m, err := webAuth(g, web.String()); err != nil || m.GetUserId() != alice.ID.String() {
		t.Fatalf("web ticket: %v, %v; want alice", m, err)
	}
	_, err := webAuth(g, relay.String())
	wantCode(t, err, connect.CodeNotFound, "")
}
