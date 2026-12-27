package gateway

import (
	"log/slog"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// ShedSecret is the password that a ShedFront logs in to its target with.
const ShedSecret = "s3cret-value"

// ShedFront is an SSH front over the resource "flood" on a real connector, for gateway_test.
type ShedFront struct {
	e *sshEnv
	b *windowBudget

	log *syncBuffer // of the pipeline
}

// NewShedFront serves c with the resource config cfg.
func NewShedFront(t *testing.T, c Connector, cfg []byte) *ShedFront {
	t.Helper()
	withConnector(t, c)
	b, log := newTestBudget(1<<40), &syncBuffer{}
	e := newSSHEnvWith(t, Config{}, func(p *Pipeline) { p.log = slog.New(slog.NewTextHandler(log, nil)) })
	e.m["rflood"] = uuid.New()
	s := testSnapshot(t, e.m, sftpSSHPolicies, nil, res{"rflood", "flood", c.Type()})
	s.Resources[0].ConfigJson = cfg
	p, err := CompilePolicy(s)
	require.NoError(t, err)
	e.f.setPolicy(p)
	return &ShedFront{e.serveBudget(t, Config{MaxSessions: 10}, stuckGraceTest, b), b, log}
}

// Client is a client of the resource.
func (f *ShedFront) Client(t *testing.T) *gossh.Client {
	t.Helper()
	return f.e.client(t, "alice+flood")
}

// OpenSSH makes commands of ssh on the resource.
func (f *ShedFront) OpenSSH(t *testing.T) func(args ...string) *exec.Cmd {
	t.Helper()
	return f.e.openSSH(t)
}

// Shed sheds the channel that got more than n bytes of input, as a pass over the limit does.
func (f *ShedFront) Shed(t *testing.T, n int64) {
	t.Helper()
	var shed *windowChannel
	ok := assert.Eventually(t, func() bool {
		f.b.mu.Lock()
		defer f.b.mu.Unlock()
		for _, c := range f.b.conns {
			for ch := range c.channels {
				if ch.read.Load() > n {
					shed = ch
					f.b.removeLocked(ch)
				}
			}
		}
		return shed != nil
	}, 10*time.Second, time.Millisecond, "no channel got the input")
	require.True(t, ok, "ended: %v, log: %s", f.Reasons(), f.Log())
	f.b.drainVictims([]*windowChannel{shed}, nil)
}

// Reasons are the reasons of the sessions that ended.
func (f *ShedFront) Reasons() []string { return f.e.endReasons() }

// Log is what the pipeline and the front logged.
func (f *ShedFront) Log() string { return f.log.String() + f.e.log.String() }
