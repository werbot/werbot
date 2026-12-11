package gateway

import (
	"io"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway/mask"
)

// maskEnabled reports whether exec output is masked under the org setting
// mask_output for a session of an agent or a human: "all" masks everyone,
// "agents" (and "", the default) only agents, "none" nobody. An unknown mode
// masks, failing closed.
func maskEnabled(mode string, agent bool) bool {
	switch mode {
	case "none":
		return false
	case "agents", "":
		return agent
	}
	return true
}

// maskExec masks the session credential and credential-shaped text in the
// output of an exec when the org masks it; a terminal is never masked, nor an
// SFTP session, whose output is the protocol and never text. The
// returned func writes the held tails and must run before the exit status is
// sent. The recording keeps the original: connectors record apart from
// Exec.Stdout and Exec.Stderr; a filtered exec records the filter's output,
// masked here first (filterOutput). The credential is read at the first write,
// after the login: a value refetched for it is masked too (Ruling C10).
func maskExec(s *Session, pol *Policy) (flush func()) {
	if s.Exec == nil || s.Command == connector.SFTPCommand || !maskEnabled(pol.MaskOutput(), s.User.Agent != nil) {
		return func() {}
	}
	secrets := func() [][]byte { return [][]byte{s.Secret.Value, s.prior.Value} }
	out, errOut := &lazyMask{w: s.Exec.Stdout, secrets: secrets}, &lazyMask{w: s.Exec.Stderr, secrets: secrets}
	s.Exec.Stdout, s.Exec.Stderr = out, errOut
	return func() {
		_ = out.Close() // the client may be gone
		_ = errOut.Close()
	}
}

// lazyMask is a mask.NewWriter over w made at the first write, with the
// secrets of that moment.
type lazyMask struct {
	w       io.Writer
	secrets func() [][]byte
	m       io.WriteCloser
}

func (l *lazyMask) Write(p []byte) (int, error) {
	if l.m == nil {
		l.m = mask.NewWriter(l.w, l.secrets(), true)
	}
	return l.m.Write(p)
}

func (l *lazyMask) Close() error {
	if l.m == nil {
		return nil
	}
	return l.m.Close()
}
