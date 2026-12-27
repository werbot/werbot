package session_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// TestEndAfterGatewayLost: the end that a gateway reports after the server gave the session
// up for good, on a heartbeat that did not name it, is the end: with its reason, command,
// counters and secret fetches, and it tells the hooks. Once, and for its own sessions only.
func TestEndAfterGatewayLost(t *testing.T) {
	for name, giveUp := range map[string]func(t *testing.T, e termEnv){
		"lost, and not named": func(t *testing.T, e termEnv) { e.lose(t); e.settle(t, e.foreign) },
		"missing":             func(t *testing.T, e termEnv) { e.settle(t, e.foreign) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newTermEnv(t)
			hook := &endCount{}
			e.svc.AddEndHook(hook, func(context.Context, uuid.UUID) bool { return true })
			e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour' WHERE id = $1", e.mine)
			giveUp(t, e)
			require.Equal(t, "gateway_lost", e.state(t, e.mine))
			before := e.ofB(t)
			told := hook.n
			end := func(f dbtest.Fixture, reason string) error {
				return e.svc.End(t.Context(), f.OrgID, f.InstanceID, e.mine, reason, &session.Counters{BytesUp: 7},
					&session.Result{Command: "id", SecretFetches: []session.SecretFetch{{Store: "main", Mount: "secret", Path: "app"}}})
			}
			require.ErrorIs(t, end(e.b, "closed"), apperr.ErrNotFound)
			require.NoError(t, end(e.a, "closed"))
			require.NoError(t, end(e.a, "again"))

			assert.Equal(t, "closed", e.state(t, e.mine))
			assert.Equal(t, 1, hook.n-told)
			events := e.events(t, e.mine)
			assert.ElementsMatch(t, []string{"secret.fetch gateway", "session.end gateway"}, events[1:])
			assert.Contains(t, events[0], "session.end")
			var command string
			var up int64
			require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT command, bytes_up FROM session WHERE id = $1", e.mine).Scan(&command, &up))
			assert.Equal(t, "id", command)
			assert.EqualValues(t, 7, up)
			assert.Equal(t, before, e.ofB(t))
		})
	}
}

// endCount counts the ends that it is told.
type endCount struct{ n int }

func (*endCount) Feature() sdk.Feature { return sdk.FeatureAIAssistant }

func (h *endCount) OnEnd(context.Context, pgx.Tx, sdk.SessionInfo) error { h.n++; return nil }
