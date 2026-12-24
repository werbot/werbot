package app

import (
	"context"
	"errors"
	"net"
	"strconv"

	"connectrpc.com/connect"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/tunnel"
)

// errSupportDenied refuses a session of support. The gateway reads it as its own refusal and
// reports the denial.
var errSupportDenied = connect.NewError(connect.CodePermissionDenied, errors.New("access denied"))

// maxDeciding is how many starts of support a replica decides at once; the others wait as
// long as their call lasts. Each reads and compiles the whole policy of its organization, and
// the starts of everybody else need the connections and the processor too.
const maxDeciding = 2

// decideSupport is session.Start.Support of st: the server decides a session of support
// itself, by the policy as it is now. A gateway knows the user from the server at once but
// decides on its last snapshot, which may be older than the access and take support for a
// regular member. The server decides for the person, also in a session of an agent: the
// gateway decides the part of the agent, which does not depend on who the sponsor is.
func (s tunnelSessions) decideSupport(st tunnel.SessionStart) func(context.Context) error {
	return func(ctx context.Context) error {
		in := policy.SessionStart{UserID: st.UserID, ResourceID: st.ResourceID, Kind: connector.Kind(st.Kind), IP: st.ClientIP, Command: st.Command}
		if in.Kind == connector.KindStream || in.Kind == connector.KindDatagram {
			if in.Port = targetPort(st.Target); in.Port == 0 { // it would pass every binding to ports
				return errSupportDenied
			}
		}
		select {
		case s.deciding <- struct{}{}:
			defer func() { <-s.deciding }()
		case <-ctx.Done():
			return ctx.Err()
		}
		ok, err := s.policy.AllowsStart(ctx, st.OrgID, in)
		if err == nil && !ok {
			err = errSupportDenied
		}
		return err
	}
}

// targetPort is the port of the target host:port; 0 without one.
func targetPort(target string) uint16 {
	_, port, _ := net.SplitHostPort(target)
	n, _ := strconv.ParseUint(port, 10, 16)
	return uint16(n)
}
