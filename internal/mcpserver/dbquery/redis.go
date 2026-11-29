package dbquery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/connector/redis"
)

func init() { Register("redis", openRedis) }

// redisCut starts the gateway's error element in place of a reply element
// past the agent's limit; the database's own werbot: errors come
// re-prefixed "ERR database: " (Ruling G9).
const redisCut = "ERR werbot: result exceeds "

var errNoCommand = errors.New("redis: the query has no command")

// redisModeCommands leave one reply per command (pub/sub and MONITOR push
// frames, HELLO a protocol, RESET and QUIT the session, CLIENT REPLY
// silenced replies, REPLCONF, SYNC, PSYNC and SCRIPT DEBUG replication or
// debugger streams): db_query sends one command and reads one reply, so it
// refuses them. A value names the only subcommand refused.
var redisModeCommands = map[string]string{
	"SUBSCRIBE": "", "PSUBSCRIBE": "", "SSUBSCRIBE": "", "UNSUBSCRIBE": "", "PUNSUBSCRIBE": "", "SUNSUBSCRIBE": "",
	"MONITOR": "", "HELLO": "", "RESET": "", "QUIT": "", "REPLCONF": "", "SYNC": "", "PSYNC": "",
	"CLIENT": "REPLY", "SCRIPT": "DEBUG",
}

// requestReply refuses a command of redisModeCommands.
func requestReply(args [][]byte) error {
	name := strings.ToUpper(string(args[0]))
	sub, ok := redisModeCommands[name]
	switch {
	case !ok:
		return nil
	case sub != "" && (len(args) < 2 || !strings.EqualFold(string(args[1]), sub)):
		return nil
	case sub != "":
		name += " " + sub
	}
	return fmt.Errorf("redis: db_query runs one command and reads its one reply: %s is not supported", name)
}

// redisConn is a warm RESP2 session through the gateway.
type redisConn struct{ *stream }

func openRedis(_ context.Context, conn net.Conn) (Conn, error) {
	return &redisConn{newStream(conn)}, nil
}

// Query runs q.Text, a redis-cli line, as one command; a command that waits
// for an approval runs again until it passes or pendingAfter ends.
func (c *redisConn) Query(ctx context.Context, q Query) (Result, error) {
	args, err := redis.SplitArgs(q.Text)
	switch {
	case err != nil:
	case len(args) == 0:
		err = errNoCommand
	default:
		err = requestReply(args)
	}
	if err != nil {
		return Result{}, sqlError{err}
	}
	cmd, limit := appendCommand(nil, args), rowLimit(q.MaxRows)
	return pollApproval(ctx, func(ctx context.Context) (Result, error) {
		return c.exchange(ctx, func() (Result, error) {
			if _, err := c.nc.Write(cmd); err != nil {
				return Result{}, err
			}
			v, err := redis.ReadReply(c.r)
			if err != nil {
				return Result{}, err
			}
			return redisResult(v, limit)
		})
	})
}

// appendCommand appends args as a RESP array of bulk strings.
func appendCommand(dst []byte, args [][]byte) []byte {
	dst = strconv.AppendInt(append(dst, '*'), int64(len(args)), 10)
	for _, a := range args {
		dst = strconv.AppendInt(append(dst, "\r\n$"...), int64(len(a)), 10)
		dst = append(append(dst, "\r\n"...), a...)
	}
	return append(dst, "\r\n"...)
}

// redisResult is the result of reply v: one row per element of an array,
// else one row, up to limit rows. An error reply is the gateway's refusal
// only after a literal "ERR werbot: " (Ruling G9), else a database error.
func redisResult(v any, limit int) (Result, error) {
	if e, ok := v.(redis.ReplyError); ok {
		if msg, gw := strings.CutPrefix(string(e), "ERR "); gw && strings.HasPrefix(msg, "werbot: ") {
			return refused(msg), nil
		}
		return Result{}, sqlError{fmt.Errorf("redis: %s", e)}
	}
	items, ok := v.([]any)
	if !ok {
		items = []any{v}
	}
	res := Result{Status: StatusOK, Columns: []string{"value"}, Rows: [][]any{}}
	for _, it := range items {
		if e, cut := it.(redis.ReplyError); cut && strings.HasPrefix(string(e), redisCut) || len(res.Rows) == limit {
			res.Truncated = true
			break
		}
		res.Rows = append(res.Rows, []any{redisText(it, &res.Truncated)})
	}
	res.RowCount = len(res.Rows)
	return res, nil
}

// redisText is a reply value as text: an array as JSON, a null as nil. A
// gateway cut element at any depth sets *cut.
func redisText(v any, cut *bool) any {
	if a, ok := v.([]any); ok {
		b, _ := json.Marshal(redisJSON(a, cut))
		return string(b)
	}
	return redisScalar(v)
}

func redisJSON(v any, cut *bool) any {
	a, ok := v.([]any)
	if !ok {
		if e, isErr := v.(redis.ReplyError); isErr && strings.HasPrefix(string(e), redisCut) {
			*cut = true
		}
		return redisScalar(v)
	}
	out := make([]any, len(a))
	for i, e := range a {
		out[i] = redisJSON(e, cut)
	}
	return out
}

func redisScalar(v any) any {
	switch v := v.(type) {
	case []byte:
		return string(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case redis.ReplyError:
		return string(v)
	}
	return v // a simple string or nil
}
