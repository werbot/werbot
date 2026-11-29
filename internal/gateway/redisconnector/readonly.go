package redisconnector

import (
	"context"
	"errors"
	"net"
	"strings"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

var (
	errNoPrimary     = errors.New("primary credential unavailable")
	errNoPerm        = errors.New("ACL GETUSER is not permitted for the primary user")
	errACLReply      = errors.New("redis: unrecognized ACL GETUSER reply")
	errAgentRejected = errors.New("agent credential rejected")
)

// CheckReadonly verifies that the agent_readonly credential of r can write
// nothing: it logs in through dial as the resource's username with primary
// (ACL GETUSER needs @admin), reads the rules of agent_username with ACL
// GETUSER, then logs in as agent_username with agent. The rules must start
// with -@all and add only +@read and commands of class read, without
// selectors, and the user must be on. Findings are has_write with the first
// five; any failure is error. detail never holds agent; the gateway's
// check redacts primary from it too.
func (Connector) CheckReadonly(ctx context.Context, r gateway.Resource, primary, agent gateway.Secret,
	dial func(ctx context.Context, network, address string) (net.Conn, error),
) (status, detail string) {
	findings, err := checkReadonly(ctx, r, primary, agent, dial)
	return gateway.ReadonlyResult(findings, err, agent)
}

func checkReadonly(ctx context.Context, r gateway.Resource, primary, agent gateway.Secret,
	dial func(ctx context.Context, network, address string) (net.Conn, error),
) ([]string, error) {
	cfg, err := resourceConfig(r)
	if err != nil {
		return nil, err
	}
	if cfg.GetAgentUsername() == "" {
		return nil, errNoAgentUsername
	}
	if len(primary.Value) == 0 {
		return nil, errNoPrimary
	}
	findings, err := aclFindings(ctx, dial, cfg, primary)
	if err != nil {
		return nil, err
	}
	db, err := dialDB(ctx, dial, cfg, login{user: cfg.GetAgentUsername(), secret: agent})
	if errors.Is(err, errAuth) {
		return nil, errAgentRejected
	}
	if err != nil {
		return nil, err
	}
	db.close()
	return findings, nil
}

// aclFindings reads ACL GETUSER agent_username as the resource's username
// and checks the rules; ctx ending closes the connection.
func aclFindings(ctx context.Context, dial func(ctx context.Context, network, address string) (net.Conn, error),
	cfg *redisv1.Config, primary gateway.Secret,
) ([]string, error) {
	db, err := dialDB(ctx, dial, cfg, login{user: cfg.GetUsername(), secret: primary})
	if err != nil {
		return nil, err
	}
	defer db.close()
	defer context.AfterFunc(ctx, db.close)()
	user := cfg.GetAgentUsername()
	if err := db.send(connredis.AppendCommand(nil, [][]byte{[]byte("ACL"), []byte("GETUSER"), []byte(user)})); err != nil {
		return nil, err
	}
	reply, err := connredis.ReadReply(db.r)
	if err != nil {
		return nil, err
	}
	return userFindings(user, reply)
}

// userFindings checks an ACL GETUSER reply of user: an error reply, no user
// and a user that is not on are errors; rules beyond read are findings.
func userFindings(user string, reply any) ([]string, error) {
	switch v := reply.(type) {
	case nil:
		return nil, errors.New("user " + user + " does not exist")
	case connredis.ReplyError:
		if strings.HasPrefix(string(v), "NOPERM") {
			return nil, errNoPerm
		}
		return nil, errors.New("redis: ACL GETUSER failed")
	}
	fields, ok := aclFields(reply)
	commands, okCmd := text(fields["commands"])
	flags, okFlags := fields["flags"].([]any)
	selectors, okSel := fields["selectors"].([]any)
	if !ok || !okCmd || !okFlags || !okSel {
		return nil, errACLReply
	}
	if !hasFlag(flags, "on") {
		return nil, errors.New("user " + user + " is disabled")
	}
	findings := ruleFindings(commands)
	if len(selectors) > 0 {
		findings = append(findings, "ACL selectors are not supported")
	}
	return findings, nil
}

// aclFields is the field map of a RESP2 ACL GETUSER reply (name, value, …).
func aclFields(reply any) (map[string]any, bool) {
	arr, ok := reply.([]any)
	if !ok || len(arr)%2 != 0 {
		return nil, false
	}
	fields := make(map[string]any, len(arr)/2)
	for i := 0; i < len(arr); i += 2 {
		name, ok := text(arr[i])
		if !ok {
			return nil, false
		}
		fields[name] = arr[i+1]
	}
	return fields, true
}

// text is a simple or bulk string reply.
func text(v any) (string, bool) {
	switch s := v.(type) {
	case string:
		return s, true
	case []byte:
		return string(s), true
	}
	return "", false
}

func hasFlag(flags []any, want string) bool {
	for _, f := range flags {
		if s, ok := text(f); ok && strings.EqualFold(s, want) {
			return true
		}
	}
	return false
}

// ruleFindings checks the commands rules of ACL GETUSER (ACL SETUSER form,
// case-insensitive): the first must be -@all; after it, a rule that takes
// commands away is fine, +@read is fine, +<cmd>[|<sub>] is fine when the
// command table classes it read (another category is not a command: opaque);
// anything else is a finding.
func ruleFindings(commands string) []string {
	rules := strings.Fields(commands)
	var findings []string
	if len(rules) > 0 && strings.EqualFold(rules[0], "-@all") {
		rules = rules[1:]
	} else {
		findings = append(findings, "commands must start with -@all")
	}
	for _, rule := range rules {
		if !readRule(rule) {
			findings = append(findings, "ACL rule "+rule+" allows non-read commands")
		}
	}
	return findings
}

// readRule reports whether rule adds no command outside class read.
func readRule(rule string) bool {
	switch {
	case strings.HasPrefix(rule, "-"):
		return true
	case strings.EqualFold(rule, "+@read"):
		return true
	case !strings.HasPrefix(rule, "+") || strings.ContainsAny(rule, `"'\`):
		return false
	}
	name, sub, _ := strings.Cut(rule[1:], "|")
	res := sqlclass.Classify(connredis.Dialect, strings.TrimSpace(name+" "+sub), sqlclass.Options{})
	return len(res.Classes) == 1 && res.Classes[0] == shellclass.Read
}
