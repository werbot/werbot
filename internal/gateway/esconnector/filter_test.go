package esconnector

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// testPAN is a published card-network test number (Ruling C29).
const testPAN = "4111111111111111"

// panFilter masks testPAN ("[pan]") in cells and in JSON documents and
// records whether it ever got the resource secret; JSON that is not one
// document is its error.
type panFilter struct{ secret atomic.Bool }

func (*panFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }

func (f *panFilter) Cell(_ string, v []byte) []byte {
	if bytes.Contains(v, []byte(marker)) {
		f.secret.Store(true)
	}
	return bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]"))
}

func (f *panFilter) JSON(v []byte) ([]byte, error) {
	if !json.Valid(v) {
		return nil, errors.New("not one document")
	}
	return f.Cell("", v), nil
}

// panES answers every path with a reply holding testPAN in the format of
// the path.
func panES(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Elastic-Product", "Elasticsearch")
	reply := map[string][2]string{
		"/logs/_search": {"application/vnd.elasticsearch+json; compatible-with=8", `{"hits":{"hits":[{"_source":{"card":"` + testPAN + `"}}]}}`},
		"/_bulk":        {"application/x-ndjson", `{"card":"` + testPAN + `"}` + "\n\n" + `{"card":"` + testPAN + `"}` + "\n"},
		"/_cat/indices": {"text/plain; charset=UTF-8", "logs " + testPAN + "\n"},
		"/cbor":         {"application/cbor", "\xa1dcardp" + testPAN},
		"/empty":        {"application/json", ""},
	}[r.URL.Path]
	w.Header().Set("Content-Type", reply[0])
	_, _ = io.WriteString(w, reply[1])
}

// Under a filter a reply passes it by its content type with its length
// fixed: JSON whole, ndjson line by line (each line one document), text as one cell; the client's
// Accept-Encoding never reaches the database; a format the filter cannot
// read is the gateway's 502 naming it, with nothing of the reply.
func TestESResponseFiltered(t *testing.T) {
	es := startES(t, panES)
	plain := serveGW(t, es, gwOpts{}).do(t, "GET", "/logs/_search", "")
	require.Contains(t, plain.Body, testPAN, "positive control")

	sf := &panFilter{}
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{Filter: gateway.NewFilter(sf)}})
	r := g.do(t, "GET", "/logs/_search", "", "Accept-Encoding", "gzip")
	require.Equal(t, http.StatusOK, r.Status)
	require.Equal(t, `{"hits":{"hits":[{"_source":{"card":"[pan]"}}]}}`, r.Body)
	require.Equal(t, strconv.Itoa(len(r.Body)), r.Header.Get("Content-Length"))
	require.Empty(t, es.requests()[1].Header.Values("Accept-Encoding"))

	r = g.do(t, "POST", "/_bulk", `{"index":{}}`)
	require.Equal(t, `{"card":"[pan]"}`+"\n\n"+`{"card":"[pan]"}`+"\n", r.Body)
	require.Equal(t, "logs [pan]\n", g.do(t, "GET", "/_cat/indices", "").Body)
	require.Empty(t, g.do(t, "GET", "/empty", "").Body)

	r = g.do(t, "GET", "/cbor", "")
	require.Equal(t, http.StatusBadGateway, r.Status)
	require.Equal(t, `{"error":{"type":"werbot_exception","reason":"werbot: response format application/cbor cannot be masked"},"status":502}`, r.Body)
	require.Equal(t, "1", r.Header.Get("X-Werbot-Response"))
}

// An encoded reply under a filter is the gateway's 502 naming its encoding.
func TestESEncodedResponseFiltered(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		esJSON(w, http.StatusOK, testPAN)
	})
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{Filter: gateway.NewFilter(&panFilter{})}})
	r := g.do(t, "GET", "/logs/_search", "")
	require.Equal(t, http.StatusBadGateway, r.Status)
	require.NotContains(t, r.Body, testPAN)
	require.Contains(t, r.Body, "werbot: response format gzip cannot be masked")
}

// A reply past dbproxy.MaxFilterBuffer under a filter fails the filter (the
// session ends pii_filter_failed) and reaches the client as a 502 without
// any of it; one of exactly the bound passes. Under a smaller agent limit
// the reply past it is the agent's 403 and the filter stays.
func TestESResponseFilterTooLarge(t *testing.T) {
	var size atomic.Int64
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		chunk := strings.Repeat("a", 1<<20)
		for left := size.Load(); left > 0; left -= int64(len(chunk)) {
			_, _ = io.WriteString(w, chunk[:min(left, int64(len(chunk)))])
			w.(http.Flusher).Flush() // chunked: no Content-Length
		}
	})
	f := gateway.NewFilter(&panFilter{})
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{Filter: f}})
	size.Store(dbproxy.MaxFilterBuffer)
	r := g.do(t, "GET", "/logs/_search", "")
	require.Equal(t, http.StatusOK, r.Status, "positive control")
	require.Len(t, r.Body, dbproxy.MaxFilterBuffer)

	size.Store(dbproxy.MaxFilterBuffer + 1)
	r = g.do(t, "GET", "/logs/_search", "")
	require.Equal(t, http.StatusBadGateway, r.Status)
	require.NotContains(t, r.Body, "aaaa")
	_, err := f.Cell("", nil)
	require.ErrorIs(t, err, gateway.ErrFilterFailed)

	f = gateway.NewFilter(&panFilter{})
	h := agentHooks(1024)
	h.Filter = f
	size.Store(2048)
	r = serveGW(t, es, gwOpts{hooks: h, cfg: agentUser}).do(t, "GET", "/logs/_search", "")
	gatewayAnswer(t, r, 403, "werbot: result exceeds 1024 bytes")
	_, err = f.Cell("", nil)
	require.NoError(t, err, "a smaller agent limit is the agent's 403, no filter failure")
}

// Under h.Mask and a filter the body is masked first: the filter never
// gets the secret the mask removes (Ruling T3-b).
func TestESFilterAfterMask(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) {
		esJSON(w, http.StatusOK, `{"v":"`+testPAN+` `+marker+`"}`)
	})
	sf := &panFilter{}
	r := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{Filter: gateway.NewFilter(sf)}}).do(t, "GET", "/logs/_search", "")
	require.Equal(t, `{"v":"[pan] `+marker+`"}`, r.Body, "positive control: the filter gets what it is given")
	require.True(t, sf.secret.Load())

	sf = &panFilter{}
	mask := func(p []byte) []byte { return bytes.ReplaceAll(p, []byte(marker), []byte("[masked]")) }
	r = serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{Mask: mask, Filter: gateway.NewFilter(sf)}}).do(t, "GET", "/logs/_search", "")
	require.Equal(t, `{"v":"[pan] [masked]"}`, r.Body)
	require.False(t, sf.secret.Load(), "the filter never got the secret")
}
