package mcpserver

import (
	"io"
	"testing"
	"time"

	gliderssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connectcli"
)

// The stdio backend runs nothing outside a recorded call of a started run.
func TestSSHBackendNeedsCallAndRun(t *testing.T) {
	b := newSSHBackend(Options{Profile: newFakeAPI(t).profile()})
	_, err := b.Exec(t.Context(), "srv", "id")
	require.ErrorIs(t, err, errNoToolCall)
	_, err = b.Exec(WithToolCall(t.Context(), uuid.New()), "srv", "id")
	require.ErrorIs(t, err, errNoRun)
	_, err = b.Dial(t.Context(), "db")
	require.ErrorIs(t, err, errNoRun)
}

// Close of a running command ends Stdout and Stderr, so the reader of a
// pending or timed-out call returns; a second Close does nothing.
func TestSSHBackendCloseEndsStreams(t *testing.T) {
	a := newFakeAPI(t)
	g := newFakeGateway(t, a.ca.PublicKey(), func(g *fakeGateway, s gliderssh.Session) { g.silent(s) })
	a.resources = []*werbotv1.AccessibleResource{g.resource()}
	b := newSSHBackend(Options{Profile: a.profile(), Dial: connectcli.Dial})
	run, err := a.profile().ExchangeAgent(t.Context(), "ops", "claude-code", "")
	require.NoError(t, err)
	b.run.Store(run)

	res, err := b.Exec(WithToolCall(WithRun(t.Context(), run.RunID), uuid.New()), "srv", "sleep 100")
	require.NoError(t, err)
	ended := make(chan struct{}, 2)
	for _, r := range []io.Reader{res.Stdout, res.Stderr} {
		go func() { _, _ = io.Copy(io.Discard, r); ended <- struct{}{} }()
	}
	require.NoError(t, res.Close())
	for range 2 {
		select {
		case <-ended:
		case <-time.After(2 * time.Second):
			t.Fatal("a stream stays open after Close")
		}
	}
	_ = res.Close()
	_, err = res.Wait()
	assert.Error(t, err, "no exit status after Close")
}
