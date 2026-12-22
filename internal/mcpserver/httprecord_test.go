package mcpserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// assertHidden fails without printing what it found.
func assertHidden(t *testing.T, v any, marker string) {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	assert.False(t, bytes.Contains(raw, []byte(marker)), "a hidden value is shown")
}

func recorded(t *testing.T, a *fakeAPI) map[string]any {
	t.Helper()
	calls := state(a, func() []*werbotv1.RecordToolCallRequest { return slices.Clone(a.toolCalls) })
	require.NotEmpty(t, calls)
	return calls[len(calls)-1].Arguments.AsMap()
}

// TestHTTPRequestTranscript: the record of a call has the hash and the size
// of the body and no header value but Content-Type and Accept; the log has none.
func TestHTTPRequestTranscript(t *testing.T) {
	const secret = "rt-k2-secret" //nolint:gosec // a synthetic marker
	a := siteAPI(t)
	up := newSite(t, func(http.ResponseWriter, *http.Request) {})
	var logs bytes.Buffer
	cs := connectServer(t, streamBackend{newFakeBackend(a, nil), up.dial}, ServerOptions{BeforeCall: withRun(uuid.New()),
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	const body = `{"v":"` + secret + `"}`
	sum := sha256.Sum256([]byte(body))
	args := map[string]any{"method": "POST", "path": "/x?a=1&access_token=" + secret + "&b", "query": map[string]any{"q": "1", "api_key": secret}, "body": body,
		"headers": map[string]any{"Authorization": "Bearer " + secret, "X-Other": secret, "content-type": "application/json", "Accept": "*/*"}, "approval_id": "a1"}

	httpRequest(t, cs, args)
	require.Len(t, up.seen(), 1)
	assert.True(t, up.seen()[0].body == body && up.seen()[0].header.Get("X-Other") == secret, "the application gets the values")
	assert.Equal(t, map[string]any{"resource": "cloud", "method": "POST", "path": "/x?a=1&access_token=[masked]&b",
		"query": map[string]any{"q": "1", "api_key": "[masked]"}, "body_sha256": hex.EncodeToString(sum[:]), "body_bytes": float64(len(body)),
		"headers":     map[string]any{"Authorization": "[masked]", "X-Other": "[masked]", "content-type": "application/json", "Accept": "*/*"},
		"approval_id": "a1"}, recorded(t, a))

	args["path"], args["method"] = "/x?%zz=1;token="+secret, "CONNECT" // refused input is recorded too
	errText(t, callTool(t, cs, "http_request", siteArgs(args)))
	assert.Equal(t, "/x?[masked]", recorded(t, a)["path"])
	assertHidden(t, state(a, func() []*werbotv1.RecordToolCallRequest { return a.toolCalls }), secret)
	assertHidden(t, logs.String(), secret)
}

// TestHTTPRequestBodyOtherCase: the body under another spelling of its name
// is refused before the call is recorded.
func TestHTTPRequestBodyOtherCase(t *testing.T) {
	a := siteAPI(t)
	cs, b := siteServer(t, a, nil)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "http_request", Arguments: siteArgs(map[string]any{"Body": "x"})})
	assert.True(t, err != nil || res.IsError)
	assert.Empty(t, state(a, func() any { return a.toolCalls }))
	_, dials := b.seen()
	assert.Empty(t, dials)
}

// TestHTTPRequestRecordFits: the arguments of an allowed call fit the 16 KiB
// the server takes; those that would not are recorded as hash and size.
func TestHTTPRequestRecordFits(t *testing.T) {
	const limit = 16 << 10 // agentic.MaxToolArguments
	headers := map[string]any{"Accept": strings.Repeat(`"`, 4<<10), "Content-Type": strings.Repeat(`"`, 4<<10)}
	for name, args := range map[string]map[string]any{
		"path":    {"path": "/?" + strings.Repeat("&", 8<<10-2)},
		"both":    {"path": "/" + strings.Repeat("a", 8<<10-1), "query": map[string]any{"q": strings.Repeat("v", 8<<10-2)}},
		"all":     {"path": "/" + strings.Repeat("a", 8<<10-1), "query": map[string]any{"q": strings.Repeat("v", 8<<10-2)}, "headers": headers},
		"headers": {"headers": headers},
	} {
		a := siteAPI(t)
		cs, _ := siteServer(t, a, newSite(t, func(http.ResponseWriter, *http.Request) {}).dial)
		assert.Equal(t, "ok", httpRequest(t, cs, args).Status, name)
		got := recorded(t, a)
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(raw), limit, name)
		assert.Equal(t, []any{"cloud", "GET"}, []any{got["resource"], got["method"]}, name)
		if name == "both" {
			assert.Len(t, got["query_sha256"], 64, "the longest known part goes first")
			assert.Equal(t, args["path"], got["path"])
		}
	}
}
