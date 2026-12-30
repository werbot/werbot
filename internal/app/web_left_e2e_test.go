//go:build unix

package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestE2EWebTerminalEndsAfterBrowserLeft: alice types into a web terminal that
// waits for a moderator, or that bob paused, and closes the page. The session
// ends within seconds as one whose client left, and so does its recording. With
// the page open it goes on.
func TestE2EWebTerminalEndsAfterBrowserLeft(t *testing.T) {
	s, _, gated, _ := gatedStack(t)
	bob := s.moderator(t)
	for name, hold := range map[string]func(*testing.T, *wsConn, uuid.UUID){
		"waits for a moderator": func(*testing.T, *wsConn, uuid.UUID) {},
		"paused": func(t *testing.T, w *wsConn, sid uuid.UUID) {
			m := moderate(t, s.url, s.url, bob, sid)
			m.expectEvent("joined")
			m.command(`{"type":"pause","reason":"check"}`)
			w.expect("Session paused: check")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, sid := gatedTerminal(t, s, gated)
			hold(t, w, sid)
			for range 3 {
				w.send("a")
			}
			reason := func() (r string) {
				require.NoError(t, s.sys.QueryRow(context.Background(), "SELECT coalesce(end_reason, '') FROM session WHERE id = $1", sid).Scan(&r))
				return r
			}
			time.Sleep(7 * time.Second) // the gateway asks after 5
			require.Empty(t, reason(), "the page is open")

			require.NoError(t, w.conn.CloseNow())
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				var logged, open int
				require.NoError(c, s.sys.QueryRow(context.Background(), `SELECT
						(SELECT count(*) FROM audit_event WHERE action = 'session.end' AND data->>'session_id' = $1::uuid::text),
						(SELECT count(*) FROM recording WHERE session_id = $1::uuid AND final_hash IS NULL)`, sid).Scan(&logged, &open))
				assert.Equal(c, "closed", reason())
				assert.Equal(c, 1, logged)
				assert.Zero(c, open, "recordings that did not end")
			}, 15*time.Second, 100*time.Millisecond)
		})
	}
}
