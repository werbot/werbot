//go:build unix

package app

import (
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cutLine is the line of a gateway that closed a connection whose session lost its access,
// because the client had not answered.
var cutLine = regexp.MustCompile(`time=(\S+) .*reason="no session is left, the access is gone and the client has not answered" session_id=(\S+)`)

// cutAt is when the gateway closed the connection of k for that reason; zero: it did not.
func (s *stack) cutAt(t *testing.T, logs *syncBuffer, k *kindOfAccess) time.Time {
	t.Helper()
	for _, m := range cutLine.FindAllStringSubmatch(logs.String(), -1) {
		if s.count(t, "SELECT count(*) FROM session s JOIN resource r ON r.id = s.resource_id WHERE s.id = $1 AND r.name = $2", m[2], k.name) > 0 {
			at, err := time.Parse(time.RFC3339, m[1])
			require.NoError(t, err)
			return at
		}
	}
	return time.Time{}
}

// gatewayInTime proves that the gateway refused one more within wsWait, however late the
// client heard of it. Behind a connection that the gateway closed the request may not have
// arrived: a command waits for its channel first, and a forward may come too late.
func (s *stack) gatewayInTime(t *testing.T, logs *syncBuffer, k *kindOfAccess) {
	t.Helper()
	cut := s.cutAt(t, logs, k)
	forward := k.name == "forward" || k.name == "port"
	if !cut.IsZero() && (!forward || cut.Before(k.asked.Add(time.Second))) {
		assert.WithinRange(t, cut, time.Time{}, k.asked.Add(wsWait), "%s: closed", k.name)
		return
	}
	var at *time.Time // in whole seconds; it comes with the next heartbeat
	if assert.Eventually(t, func() bool {
		return s.sys.QueryRow(t.Context(), `SELECT min((a.data->>'at')::timestamptz) FROM audit_event a JOIN resource r ON r.id::text = a.target_id
			WHERE a.action = 'session.deny' AND r.name = $1`, k.name).Scan(&at) == nil && at != nil
	}, 30*time.Second, 100*time.Millisecond, "%s: no refusal", k.name) {
		assert.WithinRange(t, *at, k.asked.Add(-time.Second), k.asked.Add(wsWait), "%s: refused", k.name)
	}
}
