//go:build unix

package app

import (
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replay asks for the recording of the session id as hc.
func (s *supportE2E) replay(t *testing.T, hc *http.Client, id uuid.UUID) (code int, body string) {
	t.Helper()
	return s.ask(t, hc, "GET /api/recordings/"+id.String()+".cast", "")
}

// TestE2ESupportSessionRecorded: the session of support is recorded as every other one,
// and the customer plays it, also when the access is over. With an approved access
// support plays that recording and one of alice, each time after an event for the
// customer; when the event cannot be written, by an emergency access and after the end it
// gets not a byte.
func TestE2ESupportSessionRecorded(t *testing.T) {
	s := startSupportE2E(t)
	untouched := s.untouched(t, s.home, s.other.ID)
	p := s.granted(t)
	record := func(c *consoleClient, word string) uuid.UUID {
		t.Helper()
		id := s.st.liveSession(t, "ssh", s.box)
		c.echoes(word)
		require.NoError(t, c.stdin.(io.Closer).Close())
		c.close()
		assert.Contains(t, s.st.recording(t, id.String()), word) // verified, as alice plays it
		return id
	}
	ofAlice := record(consoleAs(t, s.st, s.st.gwSSH, "alice+box", s.st.key), "word-of-alice")
	ofSam := record(s.ssh(t, s.st.gwSSH), "word-of-sam")
	views := func() int { return s.journal(t, &s.customer.ID, p.request)["session.replay"] }
	require.Zero(t, views(), "the customer plays without an event of support")

	seen := map[string]string{}
	for word, id := range map[string]uuid.UUID{"word-of-alice": ofAlice, "word-of-sam": ofSam} {
		before := views()
		code, body := s.replay(t, p.hc, id)
		assert.Equal(t, http.StatusOK, code, word)
		assert.Contains(t, body, word)
		assert.Equal(t, before+1, views(), word)
		assert.Equal(t, 1, countRows(t, s.sys, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'session.replay' AND actor_user_id = $2
			AND target_id = $3 AND data->>'support_request_id' = $4`, s.customer.ID, s.sam, id.String(), p.request.String()), word)
		seen[id.String()] = body
	}
	nothing := func(why string, status int) {
		t.Helper()
		before := views()
		for _, id := range []uuid.UUID{ofAlice, ofSam} {
			code, body := s.replay(t, p.hc, id)
			assert.Equal(t, status, code, why)
			assert.NotContains(t, body, "word-of", why)
			assert.Less(t, len(body), 200, why)
		}
		assert.Equal(t, before, views(), why)
	}
	const mark = "UPDATE support_access_request SET emergency = $2, duration = '15 minutes' WHERE id = $1"
	s.exec(t, mark, p.request, true)
	nothing("an emergency access", http.StatusForbidden)
	s.exec(t, mark, p.request, false)
	refuseEvents(t, s.pool, "session.replay")
	nothing("no event", http.StatusServiceUnavailable)

	s.ok(t, s.owner, revokeSupport, byID(p.request))
	nothing("after the end", http.StatusUnauthorized)
	for id, was := range seen {
		code, body := s.ask(t, s.owner, "GET /api/recordings/"+id+".cast", "")
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, was, body, "the customer plays what support saw")
	}
	assert.Contains(t, s.ok(t, s.owner, "/werbot.v1.SessionService/VerifyRecording", `{"sessionId": "`+ofSam.String()+`"}`), "true")
	untouched()
}
