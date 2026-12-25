package gateway

import (
	"io"
	"net/netip"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/connector"
)

// OpenRequest is what a front asks the pipeline to open.
type OpenRequest struct {
	Front    string
	Kind     Kind
	Identity Identity
	Resource string // resource name
	Target   string // KindStream, KindDatagram: host:port
	ClientIP netip.Addr
	Window   Window    // KindTerminal: initial size for the recorder
	Command  string    // KindExec, KindTerminal with a command: the command to run
	Notice   io.Writer // the user's side channel: stderr of an exec, the PTY of a terminal
	// Handshake is the user the front authenticated for Identity; nil: none.
	Handshake *Handshake
	ToolCall  uuid.UUID // an agent's tool call (sshca.EnvToolCall); uuid.Nil: none
	MFA       MFAStep
	Transport string // "tcp" | "ws" | "internal" (the web terminal) | "relay"; "": tcp
	// RemoteForward: KindStream from tcpip-forward, Target "<bind_host>:<bind_port>".
	RemoteForward bool
	// Accept accepts the KindStream channel before StartSession, for a connector
	// with PreSession; nil: the front accepts it after Open.
	Accept func() (io.ReadWriteCloser, error)
	// Action is the action the session runs: "" the one of its kind; the
	// type's SFTPAction only for an exec of connector.SFTPCommand (sftpCheck).
	Action string
	app    *AppSession // KindHTTP: the app session openApp checked
	parent *parentRef  // the session it is a child of (Session.Child); nil: none
	// portToken is the resource whose local port the SSH connection said asks
	// for a token (PortToken); uuid.Nil: none.
	portToken uuid.UUID
}

// recording reports whether the session r opens on typ is recorded, and in
// which format: a child always, as an asciicast.
func (r OpenRequest) recording(typ connector.Type) (recorded bool, format string) {
	if r.parent != nil {
		return true, connector.RecordAsciicast
	}
	return typ.Records(r.Kind), recordFormat(r, typ)
}
