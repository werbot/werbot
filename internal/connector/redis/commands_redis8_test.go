package redis

import (
	"bufio"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// Stand account (deploy/e2e/databases/README.md); test-only.
const (
	standUser     = "app"
	standPassword = "werbot-stand-pw" //nolint:gosec // test-only stand account
)

// explicitClasses is the explicit part of the Redis class rules (plan table
// "Класс Redis"): it wins over the ACL categories. A key without "|" covers
// the whole family.
var explicitClasses = map[string]shellclass.Class{
	"flushall": shellclass.Destructive, "flushdb": shellclass.Destructive, "swapdb": shellclass.Destructive,
	"trimslots": shellclass.Destructive, // Ruling T2-a
	"config":    shellclass.Privilege, "acl": shellclass.Privilege, "shutdown": shellclass.Privilege,
	"module": shellclass.Privilege, "replicaof": shellclass.Privilege, "slaveof": shellclass.Privilege,
	"monitor": shellclass.Privilege, "debug": shellclass.Privilege, "client|kill": shellclass.Privilege,
	"cluster": shellclass.Privilege, "latency": shellclass.Privilege, "slowlog": shellclass.Privilege,
	"eval": shellclass.Opaque, "evalsha": shellclass.Opaque, "eval_ro": shellclass.Opaque,
	"evalsha_ro": shellclass.Opaque, "fcall": shellclass.Opaque, "fcall_ro": shellclass.Opaque,
	"function": shellclass.Opaque, "script": shellclass.Opaque,
	"migrate": shellclass.Egress, "publish": shellclass.Write, "spublish": shellclass.Write,
}

// TestCommandTableMatchesRedis8 checks the table against COMMAND INFO and
// COMMAND DOCS of a real Redis 8: every table key is a Redis command, and
// every core command (module commands skipped, C15) with @admin, @write or
// @read classifies as the explicit rule or its first such category says.
// WERBOT_TEST_REDIS is the stand's plain host:port (make e2e-databases).
func TestCommandTableMatchesRedis8(t *testing.T) {
	addr := os.Getenv("WERBOT_TEST_REDIS")
	if addr == "" {
		t.Skip("WERBOT_TEST_REDIS is not set (make e2e-databases)")
	}
	c := dialStand(t, addr)
	modules := moduleCommands(t, c.do(t, "COMMAND", "DOCS"))
	cats := map[string][]string{}
	for _, e := range list(t, c.do(t, "COMMAND", "INFO")) {
		collectCategories(t, e, cats)
	}
	_, ok := cats["get"]
	require.True(t, ok, "COMMAND INFO lists the core commands")

	for k := range commands {
		_, ok := cats[strings.ToLower(k)]
		assert.True(t, ok, "table key %s is not a Redis 8 command", k)
		assert.False(t, modules[strings.SplitN(strings.ToLower(k), "|", 2)[0]], "table key %s is a module command (O4)", k)
	}
	checked := 0
	for _, name := range slices.Sorted(maps.Keys(cats)) {
		if strings.Contains(name, ".") || modules[strings.SplitN(name, "|", 2)[0]] {
			continue
		}
		want, ok := expectedClass(name, cats[name])
		if !ok {
			continue
		}
		checked++
		got := classify(strings.ReplaceAll(name, "|", " "))
		assert.Equal(t, want, got, "%s %v", name, cats[name])
	}
	t.Logf("checked %d core commands, skipped %d module commands", checked, len(modules))
}

func expectedClass(name string, cats []string) (shellclass.Class, bool) {
	if c, ok := explicitClasses[name]; ok {
		return c, true
	}
	if c, ok := explicitClasses[strings.SplitN(name, "|", 2)[0]]; ok {
		return c, true
	}
	for _, r := range []struct {
		cat   string
		class shellclass.Class
	}{{"@admin", shellclass.Privilege}, {"@write", shellclass.Write}, {"@read", shellclass.Read}} {
		if slices.Contains(cats, r.cat) {
			return r.class, true
		}
	}
	return "", false
}

// collectCategories adds the name and ACL categories of one COMMAND INFO
// entry and of its subcommands.
func collectCategories(t *testing.T, e any, cats map[string][]string) {
	f := list(t, e)
	require.GreaterOrEqual(t, len(f), 10, "COMMAND INFO entry")
	var cs []string
	for _, c := range list(t, f[6]) {
		cs = append(cs, text(t, c))
	}
	cats[strings.ToLower(text(t, f[0]))] = cs
	for _, sub := range list(t, f[9]) {
		collectCategories(t, sub, cats)
	}
}

// moduleCommands lists the top-level commands COMMAND DOCS marks with a
// module (vector sets have no "." in their names).
func moduleCommands(t *testing.T, docs any) map[string]bool {
	out := map[string]bool{}
	d := list(t, docs)
	for i := 0; i+1 < len(d); i += 2 {
		fields := list(t, d[i+1])
		for j := 0; j+1 < len(fields); j += 2 {
			k := text(t, fields[j])
			if k == "module" || (k == "group" && text(t, fields[j+1]) == "module") {
				out[strings.ToLower(text(t, d[i]))] = true
			}
		}
	}
	return out
}

func list(t *testing.T, v any) []any {
	l, ok := v.([]any)
	require.True(t, ok, "array reply expected, got %T", v)
	return l
}

func text(t *testing.T, v any) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	}
	t.Fatalf("string reply expected, got %T", v)
	return ""
}

type standConn struct {
	c net.Conn
	r *bufio.Reader
}

// dialStand connects to the stand and logs in as the app user.
func dialStand(t *testing.T, addr string) *standConn {
	c, err := net.DialTimeout("tcp", addr, 10*time.Second) //nolint:gosec // the stand address from WERBOT_TEST_REDIS
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Minute)))
	s := &standConn{c: c, r: bufio.NewReader(c)}
	if r := s.do(t, "AUTH", standUser, standPassword); r != "OK" {
		t.Fatal("stand login failed")
	}
	return s
}

func (s *standConn) do(t *testing.T, args ...string) any {
	buf := strconv.AppendInt([]byte{'*'}, int64(len(args)), 10)
	buf = append(buf, "\r\n"...)
	for _, a := range args {
		buf = strconv.AppendInt(append(buf, '$'), int64(len(a)), 10)
		buf = append(append(append(buf, "\r\n"...), a...), "\r\n"...)
	}
	_, err := s.c.Write(buf)
	require.NoError(t, err)
	r, err := ReadReply(s.r)
	require.NoError(t, err)
	return r
}
