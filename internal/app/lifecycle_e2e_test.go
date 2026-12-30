//go:build unix

package app

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestSuspendEndsLiveSessions: a suspension, a block and a deletion end the live SSH
// sessions of the organization within 2 s (access_revoked), their recordings
// are finished and the gateway lets nobody in, until the organization is active
// again. The sessions of another organization, on its own gateway, go on.
func TestSuspendEndsLiveSessions(t *testing.T) {
	s := startStack(t)
	org, srv, gwA := s.orgID(t), s.addResource(t, "srv", "ssh"), s.gwSSH
	s.secondOrg(t, t.TempDir())
	gwB := s.gwSSH
	shell := func(gw string) (wait func() error) {
		t.Helper()
		c, _, err := s.dial(gw, "alice+srv", s.key)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return shellOn(t, c)
	}
	works := func(gw string) func() bool {
		return func() bool {
			c, _, err := s.dial(gw, "alice+srv", s.key)
			if err != nil {
				return false
			}
			defer func() { _ = c.Close() }()
			out, err := run(c, "echo hi")
			return err == nil && out == "hi\n"
		}
	}
	svc := s.services(t)
	life := orglife.NewLifecycle(s.pool, svc.Stores, func(context.Context) ([]recordings.Window, error) { return nil, nil },
		svc.Identity.RevokeOrgSessions, svc.Support, slog.New(slog.DiscardHandler))
	admin := principal.Principal{UserID: uuid.MustParse(s.alice)}

	for _, gw := range []string{gwA, gwB} {
		require.Eventually(t, works(gw), settle, 100*time.Millisecond, "positive control")
	}
	inB := make(chan error, 1)
	waitB := shell(gwB)
	go func() { inB <- waitB() }()
	for verb, change := range map[string]func() error{
		"suspend": func() error { return life.Suspend(t.Context(), admin, org) },
		"block":   func() error { return life.Block(t.Context(), admin, org) },
		"delete":  func() error { _, err := life.DeleteByAdmin(t.Context(), admin, org); return err },
	} {
		t.Run(verb, func(t *testing.T) {
			wait := shell(gwA)
			sid := s.liveSession(t, "ssh", srv)
			called := time.Now()
			require.NoError(t, change())
			closedWithin(t, wait, 5*time.Second)
			endedAt, reason := s.sessionEndOf(t, sid)
			assert.Equal(t, "access_revoked", reason)
			assert.LessOrEqual(t, endedAt.Sub(called), terminateWithin)
			require.Eventually(t, func() bool {
				return s.count(t, "SELECT count(*) FROM recording WHERE session_id = $1 AND manifest_version IS NOT NULL", sid) == 1
			}, settle, 100*time.Millisecond, "the recording is finished")
			before := s.count(t, "SELECT count(*) FROM session WHERE org_id = $1", org)
			assert.False(t, works(gwA)(), "nobody gets in")
			assert.Equal(t, before, s.count(t, "SELECT count(*) FROM session WHERE org_id = $1", org))
			assert.True(t, works(gwB)(), "organization B")
			assert.Empty(t, inB, "the session of B goes on")

			require.NoError(t, life.Resume(t.Context(), admin, org))
			require.Eventually(t, works(gwA), settle, 100*time.Millisecond, "active again")
		})
	}
}
