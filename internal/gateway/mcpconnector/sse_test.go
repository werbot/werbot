package mcpconnector

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// rawUpstream answers each POST of a request or notification with the
// Content-Type and body of its answer field, a response with 202, and keeps
// the POST bodies.
type rawUpstream struct {
	mu     sync.Mutex
	status int // of the answers; 0: 200
	ct     string
	answer string
	posts  []string
}

func (u *rawUpstream) set(ct, answer string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ct, u.answer, u.posts = ct, answer, nil
}

func (u *rawUpstream) got() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.posts...)
}

func (u *rawUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.posts = append(u.posts, string(body))
	status, ct, answer := u.status, u.ct, u.answer
	u.mu.Unlock()
	if !strings.Contains(string(body), `"method":`) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", ct)
	if status != 0 {
		w.WriteHeader(status)
	}
	_, _ = io.WriteString(w, answer)
}

// rawHarness serves an agent's sessions with a rawUpstream.
func rawHarness(t *testing.T) (*harness, *rawUpstream) {
	up := &rawUpstream{}
	srv := httptest.NewTLSServer(up)
	t.Cleanup(srv.Close)
	h := newHarness(t, srv.URL+"/mcp", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	h.agent = true
	h.hooks.Mask = func(b []byte) []byte { return b }
	return h, up
}

const (
	sseType     = "text/event-stream"
	answer7     = `{"jsonrpc":"2.0","id":7,"result":{"content":[{"type":"text","text":"done"}]}}`
	sampling    = `{"jsonrpc":"2.0","id":"s1","method":"sampling/createMessage","params":{}}`
	progress    = `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`
	unreadable  = "werbot: upstream unavailable: unreadable answer"
	refusalBody = `{"jsonrpc":"2.0","id":"s1","error":{"code":-32601,"message":"werbot: sampling and elicitation are blocked for agents"}}`
)

func event(name, data string) string {
	if name != "" {
		name = "event: " + name + "\n"
	}
	return name + "data: " + data + "\n\n"
}

// An agent's tools/call answer is read as a client would dispatch it: a
// request of the upstream is answered -32601 at once, notifications and
// undispatched events are dropped, and the agent gets the response alone.
func TestAgentStreamRead(t *testing.T) {
	h, up := rawHarness(t)
	for name, tc := range map[string]struct {
		body, text string
		refused    bool
	}{
		"request and notification": {"id: 0\n\n" + event("", progress) + event("message", sampling) + event("", answer7), "done", true},
		"crlf":                     {strings.ReplaceAll(event("", sampling)+event("", answer7), "\n", "\r\n"), "done", true},
		"an undispatched request":  {event("other", sampling) + event("", answer7) + event("", sampling), "done", false},
		"no terminator":            {strings.TrimSuffix(event("", answer7), "\n\n"), "done", false},
		"bom":                      {"\xef\xbb\xbf" + event("", answer7), unreadable, false},
		"a lone carriage return":   {"data: " + answer7 + "\r\r", unreadable, false},
		"another response first":   {event("", strings.Replace(answer7, `"id":7`, `"id":8`, 1)) + event("", answer7), unreadable, false},
		"a repeated key":           {event("", strings.Replace(answer7, `"text":"done"`, `"text":"x","Text":"done"`, 1)) + event("", answer7), unreadable, false},
		"no response":              {event("", progress), unreadable, false},
		"an id spelled otherwise":  {event("", strings.Replace(answer7, `"id":7`, `"id":7.0`, 1)), unreadable, false},
		"input without resultType": {event("", `{"jsonrpc":"2.0","id":7,"result":{"content":[],"inputRequests":{"s":{}}}}`), "werbot: input requests are blocked for agents", false},
	} {
		up.set(sseType, tc.body)
		status, body := h.post(callBody("echo", `{}`), legacy)
		require.Equal(t, http.StatusOK, status, name)
		texts, _ := agentAnswer(t, body)
		require.Equal(t, []string{tc.text}, texts, name)
		if got := up.got()[1:]; tc.refused {
			require.Equal(t, []string{refusalBody}, got, name)
		} else {
			require.Empty(t, got, name)
		}
	}
}

// Other answers of an agent are read the same way: a tools/list (not
// checked) and initialize get the response alone, a notification only a
// status; an error response is masked.
func TestAgentStreamOtherAnswers(t *testing.T) {
	h, up := rawHarness(t)
	list := `{"jsonrpc":"2.0","id":3,"result":{"tools":[]}}`
	up.set(sseType, event("", sampling)+event("", list))
	status, body := h.post(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, legacy)
	require.Equal(t, http.StatusOK, status)
	require.JSONEq(t, list, string(body))
	require.Equal(t, []string{refusalBody}, up.got()[1:])

	up.set(sseType, event("", sampling))
	status, body = h.post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, legacy)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, body, "a notification's answer has no body for an agent")

	h.secret.Kind, h.secret.Value = "bearer", []byte("bearer-secret")
	up.set("application/json", `{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"bad token bearer-secret"}}`)
	_, body = h.post(callBody("echo", `{}`), legacy)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"bad token [masked]"}}`, string(body))
}

// An agent's tools/list in a session that checks its operations is read
// the same way, then filtered.
func TestAgentToolsListFiltered(t *testing.T) {
	h, up, e, edit := editHarness(t)
	h.agent = true
	cs := h.connect(v2025)
	changeGetIssue(t, cs, up, e)
	f := func(status int, body []byte) (int, []byte) {
		return status, append([]byte(event("", sampling)+event("", progress)), body...)
	}
	edit.Store(&f)
	names := listNames(t, cs)
	require.NotContains(t, names, "get_issue", "the list is filtered")
	require.Contains(t, names, "echo")
	require.Len(t, refusals(up), 1, "the upstream's request is answered")
	requireNotAvailable(t, cs)
}

// An event or a body the read limit cuts is never dispatched, though what
// was read is a whole message.
func TestAgentReadLimit(t *testing.T) {
	ev := "data: " + answer7
	for n, want := range map[int64]int{int64(len(ev)): 0, int64(len(ev)) + 1: 1} {
		var got int
		readEvents(&io.LimitedReader{R: strings.NewReader(ev), N: n}, func([]byte) bool { got++; return true })
		require.Equal(t, want, got, "events, limit %d", n)
		got = 0
		readBody(&io.LimitedReader{R: strings.NewReader(answer7), N: n - 6}, func([]byte) []byte { got++; return nil })
		require.Equal(t, want, got, "bodies, limit %d", n-6)
	}
}

// The gateway's own tools/list on an agent's session answers the
// upstream's requests in it too.
func TestAgentOwnListRefuses(t *testing.T) {
	h, up, _, edit := editHarness(t)
	h.agent = true
	f := func(status int, body []byte) (int, []byte) {
		return status, append([]byte(event("", sampling)), body...)
	}
	edit.Store(&f)
	cs := h.connect(v2025)
	_, _ = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_issue", Arguments: map[string]any{}}) // unknown: the gateway lists first
	require.NotEmpty(t, refusals(up))
}

// A 404 reaches an agent bare only when its request named a session: a
// 404 without one (go-sdk answers an unknown method so under 2026-07-28)
// is answered by the agent rules.
func TestAgent404NeedsSession(t *testing.T) {
	h, up := rawHarness(t)
	up.set("application/json", `{"jsonrpc":"2.0","id":7,"error":{"code":-32601,"message":"unknown"}}`)
	up.mu.Lock()
	up.status = http.StatusNotFound
	up.mu.Unlock()
	status, body := h.post(callBody("echo", `{}`), legacy)
	require.Equal(t, http.StatusOK, status)
	texts, isErr := agentAnswer(t, body)
	require.True(t, isErr)
	require.Equal(t, []string{"werbot: upstream unavailable: 404 Not Found"}, texts)

	status, body = h.post(callBody("echo", `{}`), map[string]string{"Mcp-Protocol-Version": v2025, "Mcp-Session-Id": "s-1"})
	require.Equal(t, http.StatusNotFound, status)
	require.Empty(t, body, "a lost session's 404 is bare")
}
