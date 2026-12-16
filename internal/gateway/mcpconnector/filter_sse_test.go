package mcpconnector

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// A tools/list answer as an event stream: the list response passes as the
// upstream sent it (checked: as the catalog leaves it) and never reaches
// the filter; any other message of the stream (a logging notification
// before it; unchecked, a response to another id, which a checked session
// refuses as an unreadable list answer) passes the filter (G5: only the
// answer itself is exempt).
func TestMCPExemptStreamFiltered(t *testing.T) {
	event := func(data string) string { return "event: message\ndata: " + data + "\n\n" }
	note := event(`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"card ` + testPAN + `"}}`)
	other := event(`{"jsonrpc":"2.0","id":9,"result":{"note":"other ` + testPAN + `"}}`)
	list := event(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"get_issue","description":"issue ` + testPAN + `","inputSchema":{"type":"object"}}]}}`)
	for name, tc := range map[string]struct {
		pdp    gateway.PDP
		stream string
	}{"unchecked": {nil, note + other + list}, "checked": {allowPDP{}, note + list}} {
		handle := func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, tc.stream)
		}
		plain := handlerHarness(t, handle)
		plain.hooks.PDP = tc.pdp
		_, want := plain.post(listBody, legacy)
		require.Contains(t, string(want), "card "+testPAN, "%s: positive control", name)

		h := handlerHarness(t, handle)
		sf := &panFilter{}
		h.hooks.PDP, h.hooks.Filter = tc.pdp, gateway.NewFilter(sf)
		_, got := h.post(listBody, legacy)
		require.NotContains(t, string(got), "card "+testPAN, name)
		require.Contains(t, string(got), "card [pan]", name)
		require.False(t, sf.got(`"tools"`), "%s: the list response never reaches the filter", name)
		if tc.pdp == nil {
			require.Contains(t, string(want), "other "+testPAN, "positive control")
			want := strings.NewReplacer("card "+testPAN, "card [pan]", "other "+testPAN, "other [pan]").Replace(string(want))
			require.Equal(t, want, string(got), "byte-equal but the notification and the response to another id")
		}
	}
}

// An agent's DELETE answer (an agent never opens a GET stream: 405) passes
// the filter too.
func TestMCPAgentDeleteFiltered(t *testing.T) {
	handle := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"note":"`+testPAN+`"}`)
	}
	del := func(h *harness) string {
		req, err := http.NewRequestWithContext(h.ctx, http.MethodDelete, endpoint, http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Mcp-Protocol-Version", v2025)
		res, err := h.client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return string(b)
	}
	plain := handlerHarness(t, handle)
	plain.agent = true
	require.Contains(t, del(plain), testPAN, "positive control")

	h := handlerHarness(t, handle)
	h.agent = true
	h.hooks.Filter = gateway.NewFilter(&panFilter{})
	got := del(h)
	require.NotContains(t, got, testPAN)
	require.Contains(t, got, "[pan]")
}

// oneLine keeps a one-line JSON as it is and compacts one with line breaks
// (an event's data line); multi-line text that is not JSON is refused.
func TestOneLine(t *testing.T) {
	require.Equal(t, `{"a": 1}`, string(oneLine([]byte(`{"a": 1}`))))
	require.Equal(t, `{"a":1}`, string(oneLine([]byte("{\n\"a\": 1\n}"))))
	require.Nil(t, oneLine([]byte("a\nb")))
}
