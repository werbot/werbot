package dbquery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/werbot/werbot/internal/connector/elasticsearch"
)

func init() { Register("elasticsearch", openElasticsearch) }

// maxESReply is the part of a reply body a query keeps; the rest is read
// and dropped.
const maxESReply = 1 << 20

// esMark marks the gateway's own answers; it removes the header from the
// database's (Ruling G9).
const esMark = "X-Werbot-Response"

// esConn is a warm HTTP/1.1 connection through the gateway; the gateway
// adds the login.
type esConn struct{ *stream }

func openElasticsearch(_ context.Context, conn net.Conn) (Conn, error) {
	return &esConn{newStream(conn)}, nil
}

// Query runs q.Text, "METHOD /path?query" and an optional body after a
// space or a newline, as one request; a request that waits for an approval
// runs again until it passes or pendingAfter ends.
func (c *esConn) Query(ctx context.Context, q Query) (Result, error) {
	method, uri, body, err := elasticsearch.SplitRequest(q.Text)
	if err == nil {
		_, err = newESRequest(ctx, method, uri, body)
	}
	if err != nil {
		return Result{}, sqlError{err}
	}
	limit := rowLimit(q.MaxRows)
	return pollApproval(ctx, func(ctx context.Context) (Result, error) {
		req, _ := newESRequest(ctx, method, uri, body) // checked above
		return c.exchange(ctx, func() (Result, error) { return c.run(req, limit) })
	})
}

// newESRequest is the request of a text, with Host 127.0.0.1: the gateway
// serves it as a local HTTP port (dbproxy.CheckLocalHTTP).
func newESRequest(ctx context.Context, method, uri, body string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1"+uri, strings.NewReader(body))
	if err == nil && body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, err
}

// max1xx bounds the informational responses before a final one, as
// http.Transport does.
const max1xx = 5

var errESUpgrade = errors.New("elasticsearch: the reply switches protocols")

// run sends req and reads its final reply, keeping maxESReply bytes of the
// body. A reply the gateway cut at the agent's limit (the stream ends
// inside a success body) is the truncated text read so far; the stream is
// closed.
func (c *esConn) run(req *http.Request, limit int) (Result, error) {
	if err := req.Write(c.nc); err != nil {
		return Result{}, err
	}
	resp, err := c.final(req)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxESReply+1))
	if err == nil {
		_, err = io.Copy(io.Discard, resp.Body)
	}
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF) && resp.StatusCode < http.StatusMultipleChoices && resp.Header.Get(esMark) == "":
		_ = c.nc.Close()
		return Result{Status: StatusOK, Columns: []string{"response"}, Rows: [][]any{{string(body[:min(len(body), maxESReply)])}}, RowCount: 1, Truncated: true}, nil
	case err != nil:
		return Result{}, err
	}
	return esResult(resp, body, limit)
}

// final reads the final response to req: informational ones (1xx) before
// it are skipped, up to max1xx; 101 is an error.
func (c *esConn) final(req *http.Request) (*http.Response, error) {
	for range max1xx + 1 {
		resp, err := http.ReadResponse(c.r, req)
		switch {
		case err != nil:
			return nil, err
		case resp.StatusCode == http.StatusSwitchingProtocols:
			_ = resp.Body.Close()
			return nil, errESUpgrade
		case resp.StatusCode >= http.StatusOK:
			return resp, nil
		}
		_ = resp.Body.Close()
	}
	return nil, errors.New("elasticsearch: too many informational replies")
}

// esResult is the result of a reply: the gateway's refusal (marked, Ruling
// G9), a database error (status 400 or above), the hits of a search, else
// the body as text.
func esResult(resp *http.Response, body []byte, limit int) (Result, error) {
	switch {
	case resp.Header.Get(esMark) == "1":
		return refused(esReason(body)), nil
	case resp.StatusCode >= http.StatusBadRequest:
		if reason := esReason(body); reason != "" {
			return Result{}, sqlError{fmt.Errorf("elasticsearch: http %d: %s", resp.StatusCode, reason)}
		}
		return Result{}, sqlError{fmt.Errorf("elasticsearch: http %d", resp.StatusCode)}
	case len(body) > maxESReply:
		return Result{Status: StatusOK, Columns: []string{"response"}, Rows: [][]any{{string(body[:maxESReply])}}, RowCount: 1, Truncated: true}, nil
	}
	if res, ok := esHits(body, limit); ok {
		return res, nil
	}
	return Result{Status: StatusOK, Columns: []string{"response"}, Rows: [][]any{{string(body)}}, RowCount: 1}, nil
}

// esHits is the result of a search reply (hits.hits), up to limit hits;
// ok is false for any other body.
func esHits(body []byte, limit int) (res Result, ok bool) {
	var r struct {
		Hits *struct {
			Hits []struct {
				Index  string          `json:"_index"`
				ID     string          `json:"_id"`
				Source json.RawMessage `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if json.Unmarshal(body, &r) != nil || r.Hits == nil || r.Hits.Hits == nil {
		return Result{}, false
	}
	hits := r.Hits.Hits
	res = Result{Status: StatusOK, Columns: []string{"_index", "_id", "_source"}, Rows: [][]any{}, Truncated: len(hits) > limit}
	for _, h := range hits[:min(len(hits), limit)] {
		var src any
		if h.Source != nil {
			src = string(h.Source)
		}
		res.Rows = append(res.Rows, []any{h.Index, h.ID, src})
	}
	res.RowCount = len(res.Rows)
	return res, true
}

// esReason is the reason of an error body: error.reason, or error as a
// string; "" when there is none.
func esReason(body []byte) string {
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	var d struct {
		Reason string `json:"reason"`
	}
	var s string
	switch {
	case json.Unmarshal(body, &e) != nil:
	case json.Unmarshal(e.Error, &d) == nil:
		return d.Reason
	case json.Unmarshal(e.Error, &s) == nil:
		return s
	}
	return ""
}
