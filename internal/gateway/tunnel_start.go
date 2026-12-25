package gateway

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// started is a session the server recorded: its credential, the admin slot
// when a module this instance runs asked for it (nil: none), the
// modules it requires, ascending, and when the support access of its user
// ends (zero: a regular member).
type started struct {
	ID         uuid.UUID
	Secret     Secret
	Admin      *Secret
	Required   []string
	AccessEnds time.Time
}

// StartSession records a session of kind (target: host:port for a stream; an
// exec: its authorized command, cut to the wire bound, and classes; its
// front and transport; the database of a pre-session, cut to the wire bound;
// an agent's: its run and tool call; a child's: its parent) and reveals the
// resource credential. A child gets none: an answer with one comes from a
// server that ignored the parent (ErrChildUnsupported), which closes the
// session it recorded as lost.
func (c *tunnelClient) StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes, paths []string, args startArgs) (started, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	sent := time.Now()
	resp, err := c.conn.Load().rpc.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{
		UserId: userID.String(), ResourceId: resourceID.String(), ClientIp: ip.String(), Kind: string(kind), Target: target,
		Command: TruncateUTF8(command, 65536), Classes: classes, Paths: paths[:min(len(paths), shellclass.MaxPaths)],
		AgentRunId: idString(args.RunID), ToolCallId: idString(args.ToolCall), Front: args.Front, Transport: args.Transport,
		DbName: TruncateUTF8(args.DBName, 63), AuthenticatedAt: timestampOf(args.AuthAt), AppSessionId: idString(args.AppSessionID),
		ParentSessionId: idString(args.ParentID),
	}))
	if err != nil {
		return started{}, err
	}
	id, err := uuid.Parse(resp.Msg.GetSessionId())
	if err != nil {
		return started{}, errors.New("start session: invalid session_id in response")
	}
	st := started{ID: id, Required: resp.Msg.GetRequiredModules()}
	if left := resp.Msg.GetAccessLeft(); left != nil {
		// from before the call, so a slow answer never moves the end back; by the
		// monotonic clock, so a changed wall clock moves nothing
		st.AccessEnds = sent.Add(left.AsDuration())
	}
	cred, child := resp.Msg.GetCredential(), args.ParentID != uuid.Nil
	switch {
	case child && cred != nil:
		return started{}, ErrChildUnsupported
	case child:
		return st, nil
	case cred == nil:
		return started{}, errors.New("start session: no credential in response")
	}
	st.Secret = secretOf(cred)
	if a := resp.Msg.GetAdminCredential(); a != nil {
		admin := secretOf(a)
		st.Admin = &admin
	}
	return st, nil
}
