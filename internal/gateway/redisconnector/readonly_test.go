package redisconnector

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tidwall/redcon"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// aclFake is a Redis fake that knows AUTH (fakeUsers) and answers ACL
// GETUSER with reply (raw RESP) to app only; it records the ACL calls.
type aclFake struct {
	addr  string
	mu    sync.Mutex
	reply string
	asked []string // "<logged-in user> <ACL GETUSER arg>"
}

func startACLFake(t *testing.T, reply string) *aclFake {
	t.Helper()
	f := &aclFake{reply: reply}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = ln.Addr().String()
	srv := redcon.NewServer("", f.handle, func(conn redcon.Conn) bool { conn.SetContext(""); return true }, nil)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

func (f *aclFake) handle(conn redcon.Conn, cmd redcon.Command) {
	user := conn.Context().(string)
	switch name := strings.ToUpper(string(cmd.Args[0])); {
	case name == "AUTH" && len(cmd.Args) == 3 && fakeUsers[string(cmd.Args[1])] == string(cmd.Args[2]):
		conn.SetContext(string(cmd.Args[1]))
		conn.WriteString("OK")
	case name == "AUTH":
		conn.WriteError("WRONGPASS invalid username-password pair or user is disabled.")
	case name == "ACL" && len(cmd.Args) == 3:
		f.mu.Lock()
		f.asked = append(f.asked, user+" "+string(cmd.Args[2]))
		reply := f.reply
		f.mu.Unlock()
		if user != "app" {
			conn.WriteError("NOPERM User " + user + " has no permissions to run the 'acl|getuser' command")
			return
		}
		conn.WriteRaw([]byte(reply))
	default:
		conn.WriteError("ERR unknown command")
	}
}

func (f *aclFake) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

// getuser is a RESP2 ACL GETUSER reply with flags, commands and selectors
// (raw RESP of the selectors array); passwords holds a hash marker.
func getuser(flags []string, commands, selectors string) string {
	s := "*12\r\n" + bulk("flags") + "*" + strconv.Itoa(len(flags)) + "\r\n"
	for _, f := range flags {
		s += bulk(f)
	}
	return s + bulk("passwords") + "*1\r\n" + bulk(hashMarker) + bulk("commands") + bulk(commands) +
		bulk("keys") + bulk("~*") + bulk("channels") + bulk("&*") + bulk("selectors") + selectors
}

// hashMarker stands for the password hash ACL GETUSER returns; it must
// never reach a detail.
const hashMarker = "e3b0c44298fc1c149afbf4c8996fb924-hash-marker"

// roResource is a redis resource of the fake (username app, agent_username agent).
func roResource(t *testing.T, addr string) gateway.Resource {
	return gateway.Resource{Name: "cache", Type: "redis", Config: configOf(t, addr, nil)}
}

var (
	appSecret   = gateway.Secret{Kind: "password", Value: []byte(appPass)}
	agentSecret = gateway.Secret{Kind: "password", Value: []byte(agentPass)}
)

func checkWith(t *testing.T, reply string) (status, detail string) {
	t.Helper()
	f := startACLFake(t, reply)
	return Connector{}.CheckReadonly(t.Context(), roResource(t, f.addr), appSecret, agentSecret, tcpDial)
}

// noSecret fails when detail holds a credential or the password hash.
func noSecret(t *testing.T, detail string) {
	t.Helper()
	for _, s := range []string{appPass, agentPass, hashMarker} {
		if strings.Contains(detail, s) {
			t.Fatal("a readonly detail carries a secret")
		}
	}
}

// The agent's ACL rules are read with the primary account: -@all followed
// by +@read, read commands and removals is ok (any case); any rule that adds
// a non-read command or category, rules without a leading -@all and
// selectors are has_write; the login as the agent must then succeed.
func TestRedisReadonlyCheck(t *testing.T) {
	on := []string{"on", "sanitize-payload"}
	cases := []struct {
		commands, selectors, status, detail string
	}{
		{"-@all +@read +ping", "*0\r\n", gateway.ReadonlyOK, ""},
		{"-@ALL +@READ +PING", "*0\r\n", gateway.ReadonlyOK, ""},
		{"-@all +@read -@write", "*0\r\n", gateway.ReadonlyOK, ""},
		{"-@all +get|x +xinfo|stream", "*0\r\n", gateway.ReadonlyOK, ""},
		{"+@all", "*0\r\n", gateway.ReadonlyHasWrite, "commands must start with -@all; ACL rule +@all allows non-read commands"},
		{"-@all +@read +@write", "*0\r\n", gateway.ReadonlyHasWrite, "ACL rule +@write allows non-read commands"},
		{"-@all +@dangerous", "*0\r\n", gateway.ReadonlyHasWrite, "ACL rule +@dangerous allows non-read commands"},
		{"-@all +@connection", "*0\r\n", gateway.ReadonlyHasWrite, "ACL rule +@connection allows non-read commands"},
		{"-@all +set", "*0\r\n", gateway.ReadonlyHasWrite, "ACL rule +set allows non-read commands"},
		{"-@all +config|set +acl|getuser +json.get", "*0\r\n", gateway.ReadonlyHasWrite,
			"ACL rule +config|set allows non-read commands; ACL rule +acl|getuser allows non-read commands; ACL rule +json.get allows non-read commands"},
		{"-@all allcommands", "*0\r\n", gateway.ReadonlyHasWrite, "ACL rule allcommands allows non-read commands"},
		{"-@all =get +\"get\"", "*0\r\n", gateway.ReadonlyHasWrite, "ACL rule =get allows non-read commands; ACL rule +\"get\" allows non-read commands"},
		{"+@read", "*0\r\n", gateway.ReadonlyHasWrite, "commands must start with -@all"},
		{"-@all +@read", "*1\r\n*2\r\n" + bulk("commands") + bulk("+@all"), gateway.ReadonlyHasWrite, "ACL selectors are not supported"},
	}
	for _, c := range cases {
		status, detail := checkWith(t, getuser(on, c.commands, c.selectors))
		if status != c.status || detail != c.detail {
			t.Errorf("%q: got %s %q, want %s %q", c.commands, status, detail, c.status, c.detail)
		}
		noSecret(t, detail)
	}
}

// A refusal, an unknown user, a disabled user and a reply of another shape
// are error.
func TestRedisReadonlyCheckErrors(t *testing.T) {
	cases := map[string]struct{ reply, detail string }{
		"noperm":   {"-NOPERM User app has no permissions to run the 'acl|getuser' command\r\n", "ACL GETUSER is not permitted for the primary user"},
		"other":    {"-ERR unknown subcommand\r\n", "redis: ACL GETUSER failed"},
		"no user":  {"$-1\r\n", "user agent does not exist"},
		"disabled": {getuser([]string{"off"}, "-@all +@read", "*0\r\n"), "user agent is disabled"},
		"shape":    {"*2\r\n" + bulk("flags") + "*1\r\n" + bulk("on"), "redis: unrecognized ACL GETUSER reply"},
		"map":      {":1\r\n", "redis: unrecognized ACL GETUSER reply"},
	}
	for name, c := range cases {
		status, detail := checkWith(t, c.reply)
		if status != gateway.ReadonlyError || detail != c.detail {
			t.Errorf("%s: got %s %q", name, status, detail)
		}
	}
}

// ACL GETUSER is read once, as the resource's username for agent_username;
// a rejected agent login or primary login is error without the credential.
func TestRedisReadonlyLogins(t *testing.T) {
	f := startACLFake(t, getuser([]string{"on"}, "-@all +@read", "*0\r\n"))
	status, detail := Connector{}.CheckReadonly(t.Context(), roResource(t, f.addr), appSecret,
		gateway.Secret{Kind: "password", Value: []byte("wrong-agent-pw")}, tcpDial)
	if status != gateway.ReadonlyError || detail != "agent credential rejected" {
		t.Errorf("wrong agent password: got %s %q", status, detail)
	}
	if strings.Contains(detail, "wrong-agent-pw") {
		t.Fatal("a readonly detail carries the agent credential")
	}
	if got := f.calls(); len(got) != 1 || got[0] != "app agent" {
		t.Fatalf("ACL GETUSER calls %q, want one as app for agent", got)
	}

	status, detail = Connector{}.CheckReadonly(t.Context(), roResource(t, f.addr),
		gateway.Secret{Kind: "password", Value: []byte("wrong-app-pw")}, agentSecret, tcpDial)
	if status != gateway.ReadonlyError || strings.Contains(detail, "wrong-app-pw") {
		t.Fatalf("wrong primary password: got %s", status)
	}
}

// Without the primary credential the check is error and dials nothing (G1).
func TestRedisReadonlyNeedsPrimary(t *testing.T) {
	dialed := false
	dial := func(context.Context, string, string) (net.Conn, error) { dialed = true; return nil, net.ErrClosed }
	status, detail := Connector{}.CheckReadonly(t.Context(), roResource(t, "127.0.0.1:1"), gateway.Secret{}, agentSecret, dial)
	if status != gateway.ReadonlyError || detail != "primary credential unavailable" || dialed {
		t.Fatalf("got %s %q, dialed %v", status, detail, dialed)
	}
	r := gateway.Resource{Name: "cache", Type: "redis", Config: configOf(t, "127.0.0.1:1", func(c *redisv1.Config) { c.AgentUsername = "" })}
	status, detail = Connector{}.CheckReadonly(t.Context(), r, appSecret, agentSecret, dial)
	if status != gateway.ReadonlyError || detail != "redis: agent_username is not set" || dialed {
		t.Fatalf("no agent_username: got %s %q", status, detail)
	}
}
