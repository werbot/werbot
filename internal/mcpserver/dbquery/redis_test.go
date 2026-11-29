package dbquery

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/redis"
)

// serveRedis reads each command on conn as a RESP array of bulk strings
// and writes the raw RESP answer gives for its arguments.
func serveRedis(conn net.Conn, answer func(args []string) string) {
	r := bufio.NewReader(conn)
	for {
		v, err := redis.ReadReply(r)
		if err != nil {
			return
		}
		var args []string
		for _, a := range v.([]any) {
			args = append(args, string(a.([]byte)))
		}
		if _, err := io.WriteString(conn, answer(args)); err != nil {
			return
		}
	}
}

func redisPool(t *testing.T, answer func(args []string) string) (*Pool, *atomic.Int32) {
	t.Helper()
	return pipePool(t, func(c net.Conn) { serveRedis(c, answer) })
}

func TestDBQueryRedis(t *testing.T) {
	rec := &recorder{}
	p, dials := redisPool(t, func(args []string) string {
		rec.add(strings.Join(args, "|"))
		switch args[0] {
		case "GET":
			return "$5\r\nalice\r\n"
		case "LRANGE":
			return "*5\r\n$1\r\na\r\n$1\r\nb\r\n$1\r\nc\r\n$1\r\nd\r\n$1\r\ne\r\n"
		case "INCR":
			return ":42\r\n"
		case "PING":
			return "+PONG\r\n"
		case "HGET":
			return "$-1\r\n"
		case "SCAN":
			return "*2\r\n$1\r\n0\r\n*2\r\n$2\r\nk1\r\n:7\r\n"
		}
		return "-ERR unknown command\r\n"
	})
	for _, tc := range []struct {
		text    string
		maxRows int
		want    Result
	}{
		{"GET user:1", 0, Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{{"alice"}}, RowCount: 1}},
		{"LRANGE l 0 -1", 2, Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{{"a"}, {"b"}}, RowCount: 2, Truncated: true}},
		{"INCR n", 0, Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{{"42"}}, RowCount: 1}},
		{"PING", 0, Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{{"PONG"}}, RowCount: 1}},
		{"HGET h f", 0, Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{{nil}}, RowCount: 1}},
		{"SCAN 0", 0, Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{{"0"}, {`["k1","7"]`}}, RowCount: 2}},
	} {
		res, err := nosqlQuery(t, p, "redis", tc.text, tc.maxRows)
		require.NoError(t, err, tc.text)
		assert.Equal(t, tc.want, res, tc.text)
	}
	assert.Equal(t, int32(1), dials.Load(), "the stream stays warm")
	assert.Equal(t, "GET|user:1", rec.all()[0])
}

// The command goes as the canonical RESP of its redis-cli arguments.
func TestDBQueryRedisWire(t *testing.T) {
	got := make(chan string, 1)
	p, _ := pipePool(t, func(c net.Conn) {
		b := make([]byte, 64)
		n, _ := io.ReadAtLeast(c, b, len("*3\r\n$3\r\nSET\r\n$1\r\na\r\n$3\r\nb c\r\n"))
		got <- string(b[:n])
		_, _ = io.WriteString(c, "+OK\r\n")
	})
	_, err := nosqlQuery(t, p, "redis", `SET a "b c"`, 0)
	require.NoError(t, err)
	assert.Equal(t, "*3\r\n$3\r\nSET\r\n$1\r\na\r\n$3\r\nb c\r\n", <-got)
}

func TestDBQueryRedisRefusals(t *testing.T) {
	p, dials := redisPool(t, func(args []string) string {
		if args[0] == "DEL" {
			return "-ERR werbot: query denied: not allowed (destructive)\r\n"
		}
		return "-ERR wrong number of arguments\r\n"
	})
	for range 2 {
		res, err := nosqlQuery(t, p, "redis", "DEL k", 0)
		require.NoError(t, err, "a denial is a result, not an error")
		assert.Equal(t, Result{Status: StatusDenied, Message: "werbot: query denied: not allowed (destructive)"}, res)
	}
	_, err := nosqlQuery(t, p, "redis", "GET", 0)
	require.EqualError(t, err, "redis: ERR wrong number of arguments")
	assert.Equal(t, int32(1), dials.Load(), "denials and database errors keep the warm stream")
}

// A text redis-cli cannot split never reaches the gateway.
func TestDBQueryRedisBadText(t *testing.T) {
	rec := &recorder{}
	p, _ := redisPool(t, func(args []string) string { rec.add(args[0]); return "+OK\r\n" })
	for _, text := range []string{`SET "a`, "  "} {
		_, err := nosqlQuery(t, p, "redis", text, 0)
		require.Error(t, err, text)
	}
	assert.Empty(t, rec.all())
}

// Commands after which replies no longer answer one command each never
// reach the gateway (Ruling T11-c); their other subcommands do.
func TestDBQueryRedisRequestReplyOnly(t *testing.T) {
	rec := &recorder{}
	p, dials := redisPool(t, func(args []string) string { rec.add(strings.Join(args, " ")); return "+OK\r\n" })
	for _, text := range []string{"SUBSCRIBE ch", "psubscribe c*", "SSUBSCRIBE ch", "UNSUBSCRIBE", "PUNSUBSCRIBE", "SUNSUBSCRIBE",
		"MONITOR", "HELLO", "hello 3", "RESET", "QUIT", "client reply off", "CLIENT REPLY SKIP", "REPLCONF listening-port 1",
		"SYNC", "PSYNC ? -1", "SCRIPT DEBUG yes"} {
		_, err := nosqlQuery(t, p, "redis", text, 0)
		require.ErrorContains(t, err, "redis: db_query runs one command and reads its one reply: ", text)
	}
	assert.Empty(t, rec.all())
	for _, text := range []string{"CLIENT LIST", "SCRIPT FLUSH", "CLIENT"} {
		_, err := nosqlQuery(t, p, "redis", text, 0)
		require.NoError(t, err, text)
	}
	assert.Equal(t, []string{"CLIENT LIST", "SCRIPT FLUSH", "CLIENT"}, rec.all())
	assert.Equal(t, int32(1), dials.Load(), "a refused command keeps the warm stream")
}

// The gateway's element over the agent's limit ends the rows: the result
// is truncated, its null elements are not rows.
func TestDBQueryRedisResultCut(t *testing.T) {
	p, _ := redisPool(t, func([]string) string {
		return "*4\r\n$1\r\na\r\n-ERR werbot: result exceeds 10 bytes\r\n$-1\r\n$-1\r\n"
	})
	res, err := nosqlQuery(t, p, "redis", "LRANGE l 0 -1", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{{"a"}}, RowCount: 1, Truncated: true}, res)

	nested, _ := redisPool(t, func([]string) string {
		return "*2\r\n$1\r\n0\r\n*3\r\n$1\r\na\r\n-ERR werbot: result exceeds 10 bytes\r\n$-1\r\n"
	})
	res, err = nosqlQuery(t, nested, "redis", "SCAN 0", 0)
	require.NoError(t, err)
	assert.True(t, res.Truncated, "a cut element at any depth")
	assert.Equal(t, [][]any{{"0"}, {`["a","ERR werbot: result exceeds 10 bytes",null]`}}, res.Rows)

	db, _ := redisPool(t, func([]string) string {
		return "*2\r\n-ERR database: werbot: result exceeds 10 bytes\r\n$1\r\nb\r\n"
	})
	res, err = nosqlQuery(t, db, "redis", "EXEC", 0)
	require.NoError(t, err)
	assert.False(t, res.Truncated, "a database element error is a value")
	assert.Equal(t, [][]any{{"ERR database: werbot: result exceeds 10 bytes"}, {"b"}}, res.Rows)
}

func TestDBQueryRedisPendingThenApproved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n atomic.Int32
		p, _ := redisPool(t, func([]string) string {
			if n.Add(1) == 1 {
				return "-ERR " + retryText + "\r\n"
			}
			return "+OK\r\n"
		})
		start := time.Now()
		res, err := nosqlQuery(t, p, "redis", "SET a 1", 0)
		require.NoError(t, err)
		assert.Equal(t, Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{{"OK"}}, RowCount: 1}, res)
		assert.Equal(t, approvalPoll, time.Since(start))
	})
}

// A stream that ended while idle: the query runs on a new stream.
func TestDBQueryRedisStreamEndedWhileIdle(t *testing.T) {
	ends := make(chan net.Conn, 2)
	p, dials := pipePool(t, func(c net.Conn) {
		ends <- c
		serveRedis(c, func([]string) string { return "+OK\r\n" })
	})
	_, err := nosqlQuery(t, p, "redis", "PING", 0)
	require.NoError(t, err)
	_ = (<-ends).Close()
	res, err := nosqlQuery(t, p, "redis", "PING", 0)
	require.NoError(t, err)
	assert.Equal(t, 1, res.RowCount)
	assert.Equal(t, int32(2), dials.Load())
}

// A reply the client cannot read (a RESP3 map) ends the stream.
func TestDBQueryRedisBadReplyClosesStream(t *testing.T) {
	p, dials := redisPool(t, func(args []string) string {
		if args[0] == "HGETALL" {
			return "%1\r\n+proto\r\n:3\r\n"
		}
		return "+OK\r\n"
	})
	_, err := nosqlQuery(t, p, "redis", "HGETALL h", 0)
	require.Error(t, err)
	_, err = nosqlQuery(t, p, "redis", "PING", 0)
	require.NoError(t, err)
	assert.Equal(t, int32(2), dials.Load())
}

// A call that ends while the gateway answers ends the query and its stream.
func TestDBQueryRedisContextDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p, dials := redisPool(t, func(args []string) string {
			if args[0] == "BLPOP" {
				<-hold
			}
			return "+OK\r\n"
		})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, err := p.Query(ctx, "redis", Query{Resource: "db", Text: "BLPOP q 0"})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		close(hold)

		_, err = nosqlQuery(t, p, "redis", "PING", 0)
		require.NoError(t, err)
		assert.Equal(t, int32(2), dials.Load(), "the cut stream was closed")
	})
}
