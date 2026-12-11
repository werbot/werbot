package gateway

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/werbot/werbot/internal/connector"
)

// Restrictions are what a session may not do: a moderator could not see it.
type Restrictions struct {
	NoFileTransfer bool // scp, sftp, rsync: as an exec, the sftp subsystem or a terminal command
	NoPortForward  bool // datagrams, remote forwards and streams the type records as a terminal
	NoBulkCopy     bool // a database's bulk copy (PostgreSQL COPY)
}

// RestrictAll is the restrictions of a session a gate governs.
var RestrictAll = Restrictions{NoFileTransfer: true, NoPortForward: true, NoBulkCopy: true}

// ErrRestricted refuses a channel the session's restrictions do not allow.
var ErrRestricted = fmt.Errorf("%w: restricted", ErrDenied)

// restriction is a refusal of ErrRestricted; the user reads its text.
type restriction string

func (r restriction) Error() string { return string(r) }
func (restriction) Unwrap() error   { return ErrRestricted }

// Refusals of restrict.
const (
	errNoFileTransfer restriction = "file transfer is not allowed in this session"
	errNoPortForward  restriction = "port forwarding is not allowed in this session"
)

// restrictedReason is the denial reason of a refusal of restrict; "" for
// any other error.
func restrictedReason(err error) string {
	if errors.Is(err, ErrRestricted) {
		return "restricted"
	}
	return ""
}

// restrict refuses what rs forbids of the session r opens on a resource of
// typ. A stream whose type records queries (querylog) is no forward: a
// moderator sees its queries.
func restrict(r OpenRequest, typ connector.Type, rs Restrictions) error {
	if rs.NoFileTransfer && (r.Kind == KindExec || r.Kind == KindTerminal) && IsFileTransfer(r.Command) {
		return errNoFileTransfer
	}
	if rs.NoPortForward && forwardsPort(r, typ) {
		return errNoPortForward
	}
	return nil
}

// forwardsPort reports whether r forwards a port: a datagram, a remote
// forward or a stream its type records as a terminal.
func forwardsPort(r OpenRequest, typ connector.Type) bool {
	return r.Kind == KindDatagram || r.RemoteForward || r.Kind == KindStream && typ.RecordFormat != connector.RecordQuerylog
}

// IsFileTransfer reports whether command transfers files: the sftp
// subsystem (connector.SFTPCommand), or a first word scp, sftp-server or
// rsync, with or without a path.
// ponytail: the first word only (no "env NAME=… scp"); any other exec of a
// gated session is the gate's to refuse.
func IsFileTransfer(command string) bool {
	if command == connector.SFTPCommand {
		return true
	}
	f := strings.Fields(command)
	if len(f) == 0 {
		return false
	}
	switch path.Base(f[0]) {
	case "scp", "sftp-server", "rsync":
		return true
	}
	return false
}
