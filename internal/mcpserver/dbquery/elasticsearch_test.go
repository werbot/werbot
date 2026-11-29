package dbquery

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// esPool is a pool whose streams answer every HTTP request with the
// response answer gives for it and its body; rec keeps "METHOD URI Host
// body" of each request.
func esPool(t *testing.T, answer func(r *http.Request, body string) *http.Response) (*Pool, *recorder) {
	t.Helper()
	rec := &recorder{}
	p, _ := pipePool(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		for {
			r, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			b, _ := io.ReadAll(r.Body)
			rec.add(r.Method + " " + r.RequestURI + " " + r.Host + " " + string(b))
			resp := answer(r, string(b))
			err = resp.Write(c)
			_ = resp.Body.Close()
			if err != nil {
				return
			}
		}
	})
	return p, rec
}

// esReply is a response with a JSON body, marked as the gateway's when
// werbot is set.
func esReply(status int, werbot bool, body string) *http.Response {
	r := &http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
	r.Header.Set("Content-Type", "application/json")
	if werbot {
		r.Header.Set("X-Werbot-Response", "1")
	}
	return r
}

// esDenial is the security_exception body of a refusal with reason.
func esDenial(reason string) string {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "security_exception", "reason": reason}, "status": 403})
	return string(b)
}

func TestDBQueryES(t *testing.T) {
	var headers http.Header
	p, rec := esPool(t, func(r *http.Request, _ string) *http.Response {
		switch r.URL.Path {
		case "/idx/_search":
			headers = r.Header.Clone()
			return esReply(200, false, `{"took":1,"hits":{"total":{"value":3},"hits":[`+
				`{"_index":"idx","_id":"1","_source":{"a":1}},{"_index":"idx","_id":"2","_source":{"a":2}},{"_index":"idx","_id":"3"}]}}`)
		case "/_cluster/health":
			return esReply(200, false, `{"status":"green"}`)
		}
		return esReply(404, false, `{"error":{"root_cause":[],"type":"index_not_found_exception","reason":"no such index [nope]"},"status":404}`)
	})
	res, err := nosqlQuery(t, p, "elasticsearch", `GET /idx/_search {"query":{}}`, 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"_index", "_id", "_source"}, RowCount: 3,
		Rows: [][]any{{"idx", "1", `{"a":1}`}, {"idx", "2", `{"a":2}`}, {"idx", "3", nil}}}, res)
	assert.Equal(t, "application/json", headers.Get("Content-Type"))
	assert.Empty(t, headers.Get("Authorization"), "the gateway logs in to the database")
	assert.Empty(t, headers.Get("Accept-Encoding"), "the reply is read as it is")

	res, err = nosqlQuery(t, p, "elasticsearch", "GET /idx/_search", 2)
	require.NoError(t, err)
	assert.Equal(t, 2, res.RowCount)
	assert.True(t, res.Truncated)

	res, err = nosqlQuery(t, p, "elasticsearch", "GET /_cluster/health", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"response"}, Rows: [][]any{{`{"status":"green"}`}}, RowCount: 1}, res)

	_, err = nosqlQuery(t, p, "elasticsearch", "GET /nope/_doc/1", 0)
	require.EqualError(t, err, "elasticsearch: http 404: no such index [nope]")

	assert.Equal(t, []string{
		`GET /idx/_search 127.0.0.1 {"query":{}}`,
		"GET /idx/_search 127.0.0.1 ",
		"GET /_cluster/health 127.0.0.1 ",
		"GET /nope/_doc/1 127.0.0.1 ",
	}, rec.all(), "one warm stream, Host 127.0.0.1 for the gateway's local check")
}

func TestDBQueryESRefusals(t *testing.T) {
	p, _ := esPool(t, func(r *http.Request, _ string) *http.Response {
		if r.Method == http.MethodDelete {
			return esReply(403, true, esDenial("werbot: query denied: not allowed (destructive)"))
		}
		return esReply(400, false, `{"error":"Incorrect HTTP method for uri [/i] and method [PATCH]","status":405}`)
	})
	res, err := nosqlQuery(t, p, "elasticsearch", "DELETE /i", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusDenied, Message: "werbot: query denied: not allowed (destructive)"}, res)

	_, err = nosqlQuery(t, p, "elasticsearch", "PATCH /i", 0)
	require.EqualError(t, err, "elasticsearch: http 400: Incorrect HTTP method for uri [/i] and method [PATCH]")
}

// A reply past 1 MiB keeps its first MiB as text, truncated; the rest is
// read, so the stream stays in step.
func TestDBQueryESLargeReply(t *testing.T) {
	big := `{"hits":{"hits":[{"_source":"` + strings.Repeat("x", maxESReply) + `"}]}}`
	p, rec := esPool(t, func(r *http.Request, _ string) *http.Response {
		if r.URL.Path == "/big/_search" {
			return esReply(200, false, big)
		}
		return esReply(200, false, `{"acknowledged":true}`)
	})
	res, err := nosqlQuery(t, p, "elasticsearch", "GET /big/_search", 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"response"}, res.Columns)
	assert.True(t, res.Truncated)
	assert.Len(t, res.Rows[0][0], maxESReply)

	res, err = nosqlQuery(t, p, "elasticsearch", "GET /ok", 0)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{`{"acknowledged":true}`}}, res.Rows)
	assert.Len(t, rec.all(), 2)
}

func TestDBQueryESBadText(t *testing.T) {
	p, rec := esPool(t, func(*http.Request, string) *http.Response { return esReply(200, false, "{}") })
	for _, text := range []string{"GET idx/_search", "/idx", "G3T /idx", "GET /a\x01b"} {
		_, err := nosqlQuery(t, p, "elasticsearch", text, 0)
		require.Error(t, err, strconv.Quote(text))
	}
	assert.Empty(t, rec.all())
}

// esRawPool is a pool whose streams answer the n-th request (from 0) with
// the raw bytes of reply(n); a reply ending in "<close>" closes the stream
// after the bytes before it.
func esRawPool(t *testing.T, reply func(n int) string) (*Pool, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	return pipePool(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		for {
			r, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			raw, end := strings.CutSuffix(reply(int(n.Add(1)-1)), "<close>")
			if _, err := io.WriteString(c, raw); err != nil || end {
				return
			}
		}
	})
}

// esOK is a raw 200 reply with a JSON body.
func esOK(body string) string {
	return "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
}

// Informational replies before the final one are skipped: each request
// takes exactly its own final reply.
func TestDBQueryESInformational(t *testing.T) {
	p, dials := esRawPool(t, func(n int) string {
		return "HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\nHTTP/1.1 100 Continue\r\n\r\n" + esOK(`{"n":`+strconv.Itoa(n)+`}`)
	})
	for n := range 2 {
		res, err := nosqlQuery(t, p, "elasticsearch", "GET /i", 0)
		require.NoError(t, err)
		assert.Equal(t, [][]any{{`{"n":` + strconv.Itoa(n) + `}`}}, res.Rows)
	}
	assert.Equal(t, int32(1), dials.Load())
}

// 101 or a flood of informational replies is an error that closes the stream.
func TestDBQueryESInformationalRefused(t *testing.T) {
	p, dials := esRawPool(t, func(n int) string {
		switch n {
		case 0:
			return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\n"
		case 1:
			return strings.Repeat("HTTP/1.1 103 Early Hints\r\n\r\n", max1xx+1) + esOK("{}")
		}
		return esOK("{}")
	})
	_, err := nosqlQuery(t, p, "elasticsearch", "GET /i", 0)
	require.ErrorIs(t, err, errESUpgrade)
	_, err = nosqlQuery(t, p, "elasticsearch", "GET /i", 0)
	require.EqualError(t, err, "elasticsearch: too many informational replies")
	_, err = nosqlQuery(t, p, "elasticsearch", "GET /i", 0)
	require.NoError(t, err)
	assert.Equal(t, int32(3), dials.Load())
}

// A success reply the gateway cut at the agent's limit (the stream ends
// inside the body) is the text read so far, truncated; the next query runs
// on a new stream.
func TestDBQueryESCutReply(t *testing.T) {
	p, dials := esRawPool(t, func(n int) string {
		switch n {
		case 0:
			return "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n6\r\n{\"a\":1\r\n<close>"
		case 1:
			return "HTTP/1.1 404 Not Found\r\nContent-Type: application/json\r\nContent-Length: 50\r\n\r\n{\"error\"<close>"
		}
		return esOK("{}")
	})
	res, err := nosqlQuery(t, p, "elasticsearch", "GET /i/_search", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"response"}, Rows: [][]any{{`{"a":1`}}, RowCount: 1, Truncated: true}, res)
	_, err = nosqlQuery(t, p, "elasticsearch", "GET /nope", 0)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "only a success reply is cut to a result")
	res, err = nosqlQuery(t, p, "elasticsearch", "GET /i", 0)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{"{}"}}, res.Rows)
	assert.Equal(t, int32(3), dials.Load())
}
