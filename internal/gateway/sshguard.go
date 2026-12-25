package gateway

import (
	"encoding/binary"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// Protocol guards: hard limits on the non-channel work a connection can ask for before any
// session exists, so an unauthenticated or idle connection cannot pin memory with giant
// open data, a flood of channel opens, or oversized global requests. See scaling.md.
const (
	// windowMaxOpenData caps a channel-open ExtraData (direct-tcpip host:port, datagram
	// OpenData); and a tcpip-forward / cancel-tcpip-forward payload. 4 KiB covers every real
	// request; more is abuse rejected before any work.
	windowMaxOpenData = 4 << 10
	// windowMaxHostname caps a forwarded host name (DNS maximum).
	windowMaxHostname = 253
	// windowMaxEnvBytes and windowMaxEnvVars cap the environment a session may set before
	// shell/exec, so a client cannot pin memory with giant or endless env requests. The one
	// var the gateway reads (sshca.EnvToolCall, a UUID) fits many times over.
	windowMaxEnvBytes = 64 << 10
	windowMaxEnvVars  = 128
)

// guardChannel wraps a channel handler with the per-connection open limits: it rejects an
// oversized open BEFORE any work, and counts the open against the per-connection cap from
// the moment it ARRIVES (including opens still pending Accept). An accepted channel is counted
// until the gateway and x/crypto are both done with it (windowChannel.leave), also when its
// handler returned long before. So a flood of opens — or of slow opens — cannot pass the cap,
// and a reject frees the slot at once.
func (h *sshHandler) guardChannel(next ssh.ChannelHandler) ssh.ChannelHandler {
	return func(srv *ssh.Server, conn *gossh.ServerConn, nc gossh.NewChannel, ctx ssh.Context) {
		defer recoverConn(ctx, nil)
		if len(nc.ExtraData()) > windowMaxOpenData {
			_ = nc.Reject(gossh.Prohibited, "channel open data too large")
			return
		}
		if cw := connWindowOf(ctx); cw != nil {
			if cw.chans.Add(1) > windowMaxChannelsPerConn {
				cw.chans.Add(-1)
				_ = nc.Reject(gossh.ResourceShortage, "too many channels on this connection")
				return
			}
			counted := &countedChannel{NewChannel: nc}
			next(srv, conn, counted, ctx)
			if !counted.accepted {
				cw.chans.Add(-1)
			}
			return
		}
		next(srv, conn, nc, ctx)
	}
}

// guardRequest rejects a global request whose payload is oversized (a tcpip-forward,
// cancel-tcpip-forward or resource query) before any work; the accumulated payload of
// requests a connection sends while no session exists is bounded by this cap.
func (h *sshHandler) guardRequest(next ssh.RequestHandler) ssh.RequestHandler {
	return func(ctx ssh.Context, srv *ssh.Server, req *gossh.Request) (bool, []byte) {
		defer recoverConn(ctx, nil)
		if len(req.Payload) > windowMaxOpenData {
			return false, nil
		}
		return next(ctx, srv, req)
	}
}

// countedChannel is a channel open that guardChannel counted; accepted: windowChannel.leave
// counts it out, otherwise guardChannel does.
type countedChannel struct {
	gossh.NewChannel
	accepted bool
}

// requestGuard caps the requests of one session channel.
type requestGuard struct{ envBytes, envVars int }

// refuses reports whether req is over a cap, or is a pty-req whose terminal name is longer
// than the rest of it (checked before the library). Every channel request is capped at 4 KiB,
// except exec (its command is bounded by the x/crypto 256 KiB packet and charged to the
// session slot) and env (its own 64 KiB/128-var cap). pty-req, signal, subsystem, x11-req
// and the rest need far less than 4 KiB; more is abuse dropped before gliderlabs buffers it
// (a signal before the command starts sits in gliderlabs' 128-deep sigBuf).
func (g *requestGuard) refuses(req *gossh.Request) bool {
	switch req.Type {
	case "exec":
		return false
	case "env": // a client cannot flood giant/endless env
		g.envVars++
		g.envBytes += len(req.Payload)
		return g.envVars > windowMaxEnvVars || g.envBytes > windowMaxEnvBytes
	case "pty-req":
		if p := req.Payload; len(p) >= 4 && int64(binary.BigEndian.Uint32(p)) > int64(len(p)-4) {
			return true
		}
	}
	return len(req.Payload) > windowMaxOpenData
}

// startsHandler reports whether gliderlabs starts a handler for req, which then closes the
// channel (exitWith).
func startsHandler(req *gossh.Request) bool {
	switch req.Type {
	case "shell", "exec":
		return true
	case "subsystem":
		var sub struct{ Name string }
		_ = gossh.Unmarshal(req.Payload, &sub) // gliderlabs takes the name also when bytes follow it
		return sub.Name == "sftp"
	}
	return false
}
