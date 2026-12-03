package dbquery

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pipePool is a pool whose every stream is served by serve at the other end
// of a net.Pipe; dials counts the streams. It is closed when the test ends.
func pipePool(t *testing.T, serve func(conn net.Conn)) (p *Pool, dials *atomic.Int32) {
	t.Helper()
	dials = new(atomic.Int32)
	p = NewPool(func(context.Context, string) (net.Conn, error) {
		dials.Add(1)
		client, server := net.Pipe()
		go func() {
			defer func() { _ = server.Close() }()
			serve(server)
		}()
		return client, nil
	})
	t.Cleanup(func() { _ = p.Close() })
	return p, dials
}

func nosqlQuery(t *testing.T, p *Pool, typ, text string, maxRows int) (Result, error) {
	t.Helper()
	return p.Query(t.Context(), typ, Query{Resource: "db", Text: text, MaxRows: maxRows})
}

// recorder keeps what a fake gateway received.
type recorder struct {
	mu  sync.Mutex
	got []string
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, s)
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.got...)
}

// Only the gateway's own forms carry its texts (Ruling G9): a database
// error that starts with werbot: is an error of the call, never a pending
// approval or a denial.
func TestDBQueryGatewayTextOnly(t *testing.T) {
	redis := func(reply string) func(t *testing.T) *Pool {
		return func(t *testing.T) *Pool { p, _ := redisPool(t, func([]string) string { return reply }); return p }
	}
	mongo := func(reply string) func(t *testing.T) *Pool {
		return func(t *testing.T) *Pool { p, _ := mongoPool(t, func(string) string { return reply }); return p }
	}
	es := func(mark string) func(t *testing.T) *Pool {
		return func(t *testing.T) *Pool {
			p, _ := esPool(t, func(*http.Request, string) *http.Response {
				r := esReply(403, false, esDenial(retryText))
				if mark != "" {
					r.Header.Set("X-Werbot-Response", mark)
				}
				return r
			})
			return p
		}
	}
	for _, tc := range []struct {
		name, typ, text, fail string
		pool                  func(t *testing.T) *Pool
	}{
		{"redis rewritten database error", "redis", "EVAL x 0", "redis: ERR database: " + retryText, redis("-ERR database: " + retryText + "\r\n")},
		{"redis code-less database error", "redis", "EVAL x 0", "redis: " + retryText, redis("-" + retryText + "\r\n")},
		{"redis other error code", "redis", "EVAL x 0", "redis: WRONGTYPE " + retryText, redis("-WRONGTYPE " + retryText + "\r\n")},
		{"mongodb code 13 without codeName", "mongodb", `{"ping":1,"$db":"a"}`, "mongodb error 13 (): " + retryText,
			mongo(`{"ok":0,"code":13,"errmsg":"` + retryText + `"}`)},
		{"mongodb other codeName", "mongodb", `{"ping":1,"$db":"a"}`, "mongodb error 13 (Unauthorised): " + retryText,
			mongo(`{"ok":0,"code":13,"codeName":"Unauthorised","errmsg":"` + retryText + `"}`)},
		{"mongodb other code", "mongodb", `{"ping":1,"$db":"a"}`, "mongodb error 139 (Unauthorized): " + retryText,
			mongo(`{"ok":0,"code":139,"codeName":"Unauthorized","errmsg":"` + retryText + `"}`)},
		{"elasticsearch 403 without the mark", "elasticsearch", "GET /i/_search", "elasticsearch: http 403: " + retryText, es("")},
		{"elasticsearch mark other than 1", "elasticsearch", "GET /i/_search", "elasticsearch: http 403: " + retryText, es("true")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, err := nosqlQuery(t, tc.pool(t), tc.typ, tc.text, 0)
				require.EqualError(t, err, tc.fail)
			})
		})
	}
	// A werbot: text after a literal "ERR " that is not the retry text is
	// the gateway's denial.
	p, _ := redisPool(t, func([]string) string { return "-ERR " + retryText + "; x\r\n" })
	res, err := nosqlQuery(t, p, "redis", "EVAL x 0", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusDenied, Message: retryText + "; x"}, res)
}

// max_rows 0 keeps the agent's default of 1000 rows for the three types
// (Ruling G26).
func TestDBQueryNoSQLMaxRowsDefault(t *testing.T) {
	const n = defaultMaxRows + 1
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf(`{"n":%d}`, i)
	}
	rp, _ := redisPool(t, func([]string) string {
		var b strings.Builder
		fmt.Fprintf(&b, "*%d\r\n", n)
		for range n {
			b.WriteString(":1\r\n")
		}
		return b.String()
	})
	mp, _ := mongoPool(t, func(string) string {
		return `{"ok":1,"cursor":{"id":{"$numberLong":"0"},"ns":"app.u","firstBatch":[` + strings.Join(items, ",") + `]}}`
	})
	ep, _ := esPool(t, func(*http.Request, string) *http.Response {
		hits := strings.ReplaceAll(strings.Join(items, ","), `{"n"`, `{"_index":"i","_id":"1","_source":{"n"`)
		hits = strings.ReplaceAll(hits, "}", "}}")
		return esReply(200, false, `{"hits":{"hits":[`+hits+`]}}`)
	})
	for typ, tc := range map[string]struct {
		p    *Pool
		text string
	}{
		"redis":         {rp, "LRANGE l 0 -1"},
		"mongodb":       {mp, `{"find":"u","$db":"app"}`},
		"elasticsearch": {ep, "GET /i/_search"},
	} {
		t.Run(typ, func(t *testing.T) {
			res, err := nosqlQuery(t, tc.p, typ, tc.text, 0)
			require.NoError(t, err)
			assert.Equal(t, defaultMaxRows, res.RowCount)
			assert.Len(t, res.Rows, defaultMaxRows)
			assert.True(t, res.Truncated)
		})
	}
}

// The three types wait for an approval as MySQL does: the gateway refuses
// at once in retry mode, the same text runs again every approvalPoll.
func TestDBQueryNoSQLPendingTimeout(t *testing.T) {
	for typ, text := range map[string]string{"redis": "SET a 1", "mongodb": `{"insert":"u","documents":[{}],"$db":"app"}`, "elasticsearch": "PUT /i/_doc/1 {}"} {
		t.Run(typ, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var p *Pool
				var got func() []string
				switch typ {
				case "redis":
					rec := &recorder{}
					p, _ = redisPool(t, func(args []string) string { rec.add(strings.Join(args, " ")); return "-ERR " + retryText + "\r\n" })
					got = rec.all
				case "mongodb":
					var rec *recorder
					p, rec = mongoPool(t, func(string) string {
						return `{"ok":0,"code":13,"codeName":"Unauthorized","errmsg":"` + retryText + `"}`
					})
					got = rec.all
				default:
					var rec *recorder
					p, rec = esPool(t, func(*http.Request, string) *http.Response { return esReply(403, true, esDenial(retryText)) })
					got = rec.all
				}
				res, err := nosqlQuery(t, p, typ, text, 0)
				require.NoError(t, err)
				assert.Equal(t, Result{Status: StatusPending, ApprovalID: "a1", ApprovalURL: "https://w/requests?id=a1", Message: pendingMessage}, res)
				assert.Len(t, got(), 11, "at 0s, 5s, … 50s")
			})
		})
	}
}
