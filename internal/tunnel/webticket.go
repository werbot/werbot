package tunnel

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// WebTicket is a stream ticket of the calling instance: Mode "web" opens a
// terminal on Resource, "observe" watches SessionID, "moderate" moderates it;
// "exec" runs Command and "stream" opens Target ("" is the resource's own
// endpoint) on Resource for the agent run AgentRunID, with its tool call
// ToolCallID when set. ClientIP is the requester's, UserSessionID the
// browser's cookie session (the MFA binding web:<id>).
type WebTicket struct {
	Mode, Resource         string
	SessionID              *uuid.UUID
	Cols, Rows             int
	ClientIP               netip.Addr
	UserSessionID          *uuid.UUID
	Command, Target        string
	AgentRunID, ToolCallID *uuid.UUID
}

// ticketKinds is the pipeline kind of each ticket mode; observe and moderate have none.
var ticketKinds = map[string]string{"web": "terminal", "exec": "exec", "stream": "stream", "observe": "", "moderate": ""}

// errTicketAgent is a ticket whose agent does not match its mode and run.
var errTicketAgent = fmt.Errorf("stream ticket agent mismatch: %w", apperr.ErrNotFound)

// userByWebTicket resolves ticket of the caller's instance; the ticket is
// read, never spent.
func (hd *Handler) userByWebTicket(ctx context.Context, g Gateway, ticket string) (User, *WebTicket, error) {
	id, err := parseID(ticket, "web_ticket")
	if err != nil {
		return User{}, nil, err
	}
	u, wt, err := hd.d.Users.ByWebTicket(ctx, g.OrgID, g.InstanceID, id)
	if err != nil {
		return User{}, nil, err
	}
	if err := ticketAgent(u, wt); err != nil {
		return User{}, nil, err
	}
	return u, &wt, nil
}

// ticketAgent checks the agent of a ticket's user: an exec or stream ticket
// is answered only with the agent of exactly its run (its user is the run's
// sponsor), a terminal, observe or moderate ticket only without an agent or run.
func ticketAgent(u User, wt WebTicket) error {
	switch wt.Mode {
	case "exec", "stream":
		if wt.AgentRunID != nil && u.Agent != nil && u.Agent.RunID == *wt.AgentRunID {
			return nil
		}
	case "web", "observe", "moderate":
		if wt.AgentRunID == nil && u.Agent == nil {
			return nil
		}
	}
	return errTicketAgent
}

// webTicketOf is wt as the gateway gets it; nil for nil.
func webTicketOf(wt *WebTicket) *gatewayv1.WebTicket {
	if wt == nil {
		return nil
	}
	out := &gatewayv1.WebTicket{Mode: wt.Mode, Kind: ticketKinds[wt.Mode], Resource: wt.Resource, Cols: int32(wt.Cols), Rows: int32(wt.Rows), //nolint:gosec // ticket windows are bounded
		Command: wt.Command, Target: wt.Target, SessionId: rpcid.String(wt.SessionID), AgentRunId: rpcid.String(wt.AgentRunID), ToolCallId: rpcid.String(wt.ToolCallID)}
	if wt.ClientIP.IsValid() {
		out.ClientIp = wt.ClientIP.String()
	}
	return out
}
