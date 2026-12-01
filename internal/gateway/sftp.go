package gateway

import (
	"github.com/cedar-policy/cedar-go"

	"github.com/werbot/werbot/internal/connector"
)

// sftpBaselineID is the agent baseline policy every server that knows the sftp
// actions emits, with or without agents.
const sftpBaselineID cedar.PolicyID = "agent:baseline:sftp"

// ServesSFTP reports whether the snapshot comes from a server that knows the
// sftp actions: an older one has no command or path rules on them, so the
// gateway serves no SFTP on its snapshots (Ruling G8).
func (p *Policy) ServesSFTP() bool {
	return p.policies.Get(sftpBaselineID) != nil
}

// sftpCheck admits connector.SFTPCommand only as an exec on the sftp action
// of typ, and an action in r only as that; a request without either passes.
// A type without SFTP, or a snapshot of a server that does not know it, is
// ErrUnsupportedKind; anything else ErrDenied (Ruling G17).
func (p *Pipeline) sftpCheck(pol *Policy, r OpenRequest, typ connector.Type) error {
	if r.Action == "" && r.Command != connector.SFTPCommand {
		return nil
	}
	if r.Action == "" || r.Kind != KindExec || r.Command != connector.SFTPCommand {
		return ErrDenied
	}
	action, ok := typ.SFTPAction()
	switch {
	case !ok:
		return ErrUnsupportedKind
	case r.Action != action:
		return ErrDenied
	case !pol.ServesSFTP():
		p.log.Warn("sftp: the server's policy does not know ssh.sftp; upgrade the server")
		return ErrUnsupportedKind
	}
	return nil
}

// recordFormat is the recording format of the session r opens on typ: an
// SFTP session logs its operations as querylog, any other the type's format.
func recordFormat(r OpenRequest, typ connector.Type) string {
	if r.Command == connector.SFTPCommand {
		return connector.RecordQuerylog
	}
	return typ.RecordFormat
}
