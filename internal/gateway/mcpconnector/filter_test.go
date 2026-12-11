package mcpconnector

import (
	"bufio"
	"bytes"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// testPAN is a published card-network test number (Ruling C29).
const testPAN = "4111111111111111"

// panFilter masks testPAN ("[pan]") and keeps every JSON document it gets;
// a document holding refuse (when set) is its error.
type panFilter struct {
	mu     sync.Mutex
	docs   []string
	refuse string
}

func (*panFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }

func (*panFilter) Cell(_ string, v []byte) []byte {
	return bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]"))
}

func (f *panFilter) JSON(v []byte) ([]byte, error) {
	if f.refuse != "" && bytes.Contains(v, []byte(f.refuse)) {
		return nil, errors.New("not a document it can mask")
	}
	f.mu.Lock()
	f.docs = append(f.docs, string(v))
	f.mu.Unlock()
	return f.Cell("", v), nil
}

// got reports whether a document the filter got holds s.
func (f *panFilter) got(s string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.docs {
		if strings.Contains(d, s) {
			return true
		}
	}
	return false
}

const (
	initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	listBody = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
)

// filteredHarness is upstreamHarness under a panFilter.
func filteredHarness(t *testing.T, opts mcptest.Options) (*harness, *panFilter) {
	h, _ := upstreamHarness(t, opts)
	sf := &panFilter{}
	h.hooks.Filter = gateway.NewFilter(sf)
	return h, sf
}

// A person's tools/call result passes the filter, as JSON and as an event
// stream; the answers to initialize and tools/list never reach it and come
// as the upstream sent them (G5).
func TestMCPResultsFiltered(t *testing.T) {
	call := callBody("echo", `{"card":"`+testPAN+`"}`)
	for _, opts := range []mcptest.Options{{Stateless: true, JSONResponse: true}, {Stateless: true}} {
		plain, _ := upstreamHarness(t, opts)
		_, body := plain.post(call, legacy)
		require.Contains(t, string(body), testPAN, "positive control")

		h, sf := filteredHarness(t, opts)
		_, body = h.post(call, legacy)
		require.NotContains(t, string(body), testPAN)
		require.Contains(t, string(body), "[pan]")
		for _, req := range []string{initBody, listBody} {
			_, want := plain.post(req, legacy)
			_, got := h.post(req, legacy)
			require.Equal(t, string(want), string(got), "byte-equal: %s", req)
		}
		require.False(t, sf.got(`"serverInfo"`), "an initialize answer reached the filter")
		require.False(t, sf.got(`"tools":[`), "a tools/list answer reached the filter")
	}
}

// An agent's result is masked, then filtered (the filter never gets the
// secret the mask removes), then cut to AgentResultMax.
func TestMCPAgentResultsFiltered(t *testing.T) {
	const secret = "hdr-secret-value"
	h, _ := agentHarness(t, mcptest.Options{Stateless: true}, true)
	h.secret = gateway.Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"` + secret + `"}`)}
	_, body := h.post(callBody("echo", `{"q":"`+testPAN+` `+secret+`"}`), legacy)
	require.Contains(t, string(body), testPAN, "positive control")

	sf := &panFilter{}
	h.hooks.Filter = gateway.NewFilter(sf)
	_, body = h.post(callBody("echo", `{"q":"`+testPAN+` `+secret+`"}`), legacy)
	texts, _ := agentAnswer(t, body)
	require.Equal(t, []string{`{"q":"[pan] [masked]"}`}, texts)
	require.False(t, sf.got(secret), "the filter never got the secret")

	_, body = h.post(callBody("echo", `{"q":"`+testPAN+strings.Repeat("a", 100<<10)+`"}`), legacy)
	require.LessOrEqual(t, len(body), AgentResultMax)
	require.NotContains(t, string(body), testPAN)
	require.Contains(t, string(body), "[truncated: ")
}

// handlerHarness serves a person's sessions of an upstream answering with handle.
func handlerHarness(t *testing.T, handle http.HandlerFunc) *harness {
	srv := httptest.NewTLSServer(handle)
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	return newHarness(t, srv.URL+"/mcp", string(ca))
}

// An answer of another content type is refused under a filter and nothing
// of it is sent; a JSON answer past dbproxy.MaxFilterBuffer fails the
// filter, and nothing of it is sent either.
func TestMCPFilterRefusals(t *testing.T) {
	var size int
	handle := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("big") || size > 0 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `"`+strings.Repeat("a", size-2)+`"`)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "card "+testPAN)
	}
	call := callBody("echo", `{}`)
	_, body := handlerHarness(t, handle).post(call, legacy)
	require.Contains(t, string(body), testPAN, "positive control")

	h := handlerHarness(t, handle)
	f := gateway.NewFilter(&panFilter{})
	h.hooks.Filter = f
	_, body = h.post(call, legacy)
	require.NotContains(t, string(body), testPAN)
	require.Contains(t, string(body), "werbot: response format text/plain cannot be masked")

	size = dbproxy.MaxFilterBuffer
	_, body = h.post(call, legacy)
	require.Contains(t, string(body), "aaaa", "positive control: a body of the bound passes")
	size = dbproxy.MaxFilterBuffer + 1
	_, body = h.post(call, legacy)
	require.NotContains(t, string(body), "aaaa")
	_, err := f.Cell("", nil)
	require.ErrorIs(t, err, gateway.ErrFilterFailed)
}

// A long-lived GET event stream passes the filter event by event as the
// events arrive; an event past dbproxy.MaxFilterBuffer, or one the filter
// refuses, fails the filter and ends the stream without any of it.
func TestMCPStreamFiltered(t *testing.T) {
	event := `{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"` + testPAN + `"}}`
	// stream opens a GET stream of an upstream that sends each event of next
	// as it comes, event first (a person's unfiltered stream sends its
	// headers with the first bytes).
	stream := func(h func(http.HandlerFunc) *harness) (chan<- string, *bufio.Reader) {
		next := make(chan string, 1)
		next <- event
		g := h(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			for ev := range next {
				_, _ = io.WriteString(w, "event: message\ndata: "+ev+"\n\n")
				w.(http.Flusher).Flush()
			}
		})
		t.Cleanup(func() { close(next) }) // before the upstream's Close, which waits for the handler
		req, err := http.NewRequestWithContext(g.ctx, http.MethodGet, endpoint, http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", v2025)
		res, err := g.client().Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = res.Body.Close() })
		return next, bufio.NewReader(res.Body)
	}
	data := func(br *bufio.Reader) string {
		for {
			line, err := br.ReadString('\n')
			if err != nil || strings.HasPrefix(line, "data:") {
				return line
			}
		}
	}
	_, plain := stream(func(handle http.HandlerFunc) *harness { return handlerHarness(t, handle) })
	require.Contains(t, data(plain), testPAN, "positive control")

	f := gateway.NewFilter(&panFilter{})
	next, br := stream(func(handle http.HandlerFunc) *harness {
		h := handlerHarness(t, handle)
		h.hooks.Filter = f
		return h
	})
	for i := range 2 {
		if i > 0 {
			next <- event
		}
		line := data(br)
		require.NotContains(t, line, testPAN)
		require.Contains(t, line, "[pan]", "each event as it arrives")
	}
	next <- `"` + strings.Repeat("a", dbproxy.MaxFilterBuffer) + `"`
	require.NotContains(t, data(br), "aaaa", "the stream ends without the event")
	_, err := f.Cell("", nil)
	require.ErrorIs(t, err, gateway.ErrFilterFailed)

	f = gateway.NewFilter(&panFilter{refuse: "refuse"})
	next, br = stream(func(handle http.HandlerFunc) *harness {
		h := handlerHarness(t, handle)
		h.hooks.Filter = f
		return h
	})
	require.Contains(t, data(br), "[pan]", "positive control: the first event passes")
	next <- `{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"refuse ` + testPAN + `"}}`
	require.NotContains(t, data(br), "refuse", "the stream ends without the refused event")
	_, err = f.Cell("", nil)
	require.ErrorIs(t, err, gateway.ErrFilterFailed)
}

// An agent's answer other than to tools/call passes the filter too (a
// ping's), but not the answer to initialize.
func TestMCPAgentAnswersFiltered(t *testing.T) {
	handle := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		id := `3`
		if strings.Contains(string(body), `"initialize"`) {
			id = `1`
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+id+`,"result":{"note":"`+testPAN+`"}}`)
	}
	ping := `{"jsonrpc":"2.0","id":3,"method":"ping"}`
	plain := handlerHarness(t, handle)
	plain.agent = true
	_, body := plain.post(ping, legacy)
	require.Contains(t, string(body), testPAN, "positive control")

	h := handlerHarness(t, handle)
	h.agent = true
	h.hooks.Filter = gateway.NewFilter(&panFilter{})
	_, body = h.post(ping, legacy)
	require.NotContains(t, string(body), testPAN)
	require.Contains(t, string(body), "[pan]")
	_, body = h.post(initBody, legacy)
	require.Contains(t, string(body), testPAN, "an initialize answer passes as it is")
}
