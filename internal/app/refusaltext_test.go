package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A refusal whose text holds a NUL, which the database does not take, is
// stored with U+FFFD in its place, together with the rest of its heartbeat;
// an agent's is counted, pauses the run on the fifth in a row and, for a
// secrets class, queues agent_alert.
func TestRefusalWithNULIsStored(t *testing.T) {
	s := startStack(t)
	res := s.addResource(t, "web", "echo")
	client := instanceClient(t, s.gwData)
	ctx := context.Background()
	org := s.orgID(t)

	t.Run("one heartbeat", func(t *testing.T) {
		bob := dbtest.User(t, s.pool, org, "member")
		started, err := client.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{
			UserId: s.alice, ResourceId: res.String(), ClientIp: "10.0.0.1", Kind: "stream", Target: "web:80"}))
		require.NoError(t, err)
		sctx, cancel := context.WithCancel(ctx)
		defer cancel()
		require.NoError(t, client.Connect(sctx).Send(&gatewayv1.ConnectRequest{Msg: &gatewayv1.ConnectRequest_Heartbeat{Heartbeat: &gatewayv1.Heartbeat{
			Version: "test", Denials: []*gatewayv1.Denial{
				{UserId: bob.String(), Resource: "web", Kind: "exec", Target: "uname", Reason: "denied"},
				{UserId: s.alice, KeyFingerprint: "k\x00", Resource: "web\x00", Kind: "exec\x00", Target: "a\x00b", Reason: "denied"},
				{UserId: s.alice, SessionId: started.Msg.GetSessionId(), Resource: "web", Kind: "terminal", Target: "c\x00d",
					Paths: []string{"/p\x00"}, Reasons: []string{"path:\x00"}, Reason: "denied"},
			}}}}))

		// the batch is one transaction: the other user's row shows it was stored
		require.Eventually(t, func() bool {
			return s.count(t, "SELECT count(*) FROM audit_event WHERE action = 'session.deny' AND actor_user_id = $1", bob) == 1
		}, 5*time.Second, 20*time.Millisecond)
		assert.Equal(t, 1, s.count(t, `SELECT count(*) FROM audit_event WHERE action = 'session.deny' AND target_id = $1
			AND data->>'target' = $2 AND data->>'kind' = $3 AND data->>'key_fingerprint' = $4`, "web\uFFFD", "a\uFFFDb", "exec\uFFFD", "k\uFFFD"))
		assert.Equal(t, 1, s.count(t, `SELECT count(*) FROM audit_event WHERE action = 'session.command_denied'
			AND data->>'command' = $1 AND data->'paths'->>0 = $2 AND data->'reasons'->>0 = $3`, "c\uFFFDd", "/p\uFFFD", "path:\uFFFD"))
	})

	run := dbtest.AgentRun(t, s.pool, org, dbtest.Agent(t, s.pool, org, uuid.MustParse(s.alice), "a1"), 10, 4)
	refuse := func(t *testing.T, command, class string) bool {
		t.Helper()
		got, err := client.RecordDenial(ctx, connect.NewRequest(&gatewayv1.RecordDenialRequest{RunId: run.String(),
			Resource: "web", Command: command, Classes: []string{class}, Reasons: []string{"agent:\x00"}}))
		require.NoError(t, err)
		return got.Msg.GetPaused()
	}
	rows := func() int {
		return s.count(t, "SELECT count(*) FROM audit_event WHERE action = 'session.deny' AND data->>'agent_run_id' = $1", run.String())
	}

	t.Run("agent_alert", func(t *testing.T) {
		mails := func() int {
			return s.count(t, "SELECT count(*) FROM river_job WHERE kind = 'send_email' AND args->>'template' = 'agent_alert'")
		}
		require.Zero(t, mails())
		assert.False(t, refuse(t, "cat "+strings.Repeat("\x00", 1020), "secrets"), "the longest command of the wire")
		assert.Positive(t, mails())
		assert.Equal(t, 1, rows())
	})

	t.Run("pause on the fifth", func(t *testing.T) {
		before := rows()
		for i := before; i < 5; i++ {
			assert.Equal(t, i == 4, refuse(t, "rm -rf /\x00", "destructive"), "denial %d", i+1)
		}
		assert.Equal(t, 5, rows())
	})
}
