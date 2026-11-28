package mysqlconnector

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway"
)

// maxReadonlyFindings bounds the findings in a has_write detail.
const maxReadonlyFindings = 5

// readPrivs are the only privileges an agent_readonly account may hold.
var readPrivs = []string{"SELECT", "SHOW VIEW", "USAGE"}

var errNoGrants = errors.New("mysql: no grants")

// CheckReadonly verifies that the agent_readonly credential of r can write
// nothing: it logs in as agent_username with agent through dial and reads
// SHOW GRANTS and the server's mandatory_roles. Findings are has_write with
// the first five; any failure is error. primary is not used. Views and
// routines that run with their definer's rights are not checked: the agent
// session's READ ONLY mode bounds them.
func (Connector) CheckReadonly(ctx context.Context, r gateway.Resource, _, agent gateway.Secret,
	dial func(ctx context.Context, network, address string) (net.Conn, error),
) (status, detail string) {
	findings, err := checkReadonly(ctx, r, agent, dial)
	switch {
	case err != nil:
		return gateway.ReadonlyError, agent.Redact(err.Error())
	case len(findings) > 0:
		return gateway.ReadonlyHasWrite, strings.Join(findings[:min(len(findings), maxReadonlyFindings)], "; ")
	}
	return gateway.ReadonlyOK, ""
}

func checkReadonly(ctx context.Context, r gateway.Resource, agent gateway.Secret, dial client.Dialer) (_ []string, err error) {
	defer recoverLogin(&err)
	cfg, err := resourceConfig(r)
	if err != nil {
		return nil, err
	}
	if cfg.GetAgentUsername() == "" {
		return nil, errNoAgentUsername
	}
	c, err := dialDB(ctx, dial, cfg, dbLogin{User: cfg.GetAgentUsername(), Secret: agent})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return readonlyCheck(ctx, c)
}

// readonlyCheck reads the grants of c's account and the server's
// mandatory_roles (an unknown variable, as on MariaDB, has none); ctx
// ending closes c.
func readonlyCheck(ctx context.Context, c *client.Conn) ([]string, error) {
	defer context.AfterFunc(ctx, func() { _ = c.Conn.Conn.Close() })()
	lines, err := column(c, "SHOW GRANTS")
	if err == nil && len(lines) == 0 {
		err = errNoGrants
	}
	if err != nil {
		return nil, err
	}
	findings := checkGrants(lines)
	roles, err := column(c, "SELECT @@GLOBAL.mandatory_roles")
	if me, ok := errors.AsType[*mysql.MyError](err); ok && me.Code == mysql.ER_UNKNOWN_SYSTEM_VARIABLE {
		roles, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(roles, func(v string) bool { return strings.TrimSpace(v) != "" }) {
		findings = append(findings, "mandatory roles are not supported")
	}
	return findings, nil
}

// column is the first column of the rows query answers; NULL is "".
func column(c *client.Conn, query string) ([]string, error) {
	r, err := c.Execute(query)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if r.Resultset == nil || r.ColumnNumber() == 0 {
		return nil, errNoRow
	}
	out := make([]string, r.RowNumber())
	for i := range out {
		if out[i], err = r.GetString(i, 0); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// checkGrants is the findings of SHOW GRANTS lines, in line order: each
// privilege other than readPrivs as "<PRIV> ON <object>" (column lists
// dropped), a grant option as "GRANT OPTION ON <object>", a role grant, and
// any line that is not "GRANT … TO …" with every quote and parenthesis of
// its privileges and object closed. What follows " TO " (the account,
// MariaDB's password hash) never reaches a finding.
func checkGrants(lines []string) []string {
	var findings []string
	for _, line := range lines {
		findings = append(findings, grantFindings(line)...)
	}
	return findings
}

func grantFindings(line string) []string {
	rest, ok := strings.CutPrefix(line, "GRANT ")
	to := indexOutside(rest, " TO ")
	if !ok || to < 0 || !balanced(rest[:to]) {
		return []string{"unrecognized grant line"}
	}
	head, tail := rest[:to], rest[to:]
	on := indexOutside(head, " ON ")
	if on < 0 {
		return []string{"role grants are not supported: " + head}
	}
	obj := head[on+len(" ON "):]
	var out []string
	for _, p := range splitPrivs(head[:on]) {
		if !slices.ContainsFunc(readPrivs, func(r string) bool { return strings.EqualFold(r, p) }) {
			out = append(out, p+" ON "+obj)
		}
	}
	if strings.Contains(tail, " WITH GRANT OPTION") { // the tail's quotes may not pair: never trust them
		out = append(out, "GRANT OPTION ON "+obj)
	}
	return out
}

// splitPrivs splits a privilege list on commas outside parentheses and
// quotes and drops each privilege's column list.
func splitPrivs(s string) []string {
	var out []string
	for {
		i, _ := scanOutside(s, func(rest string, depth int) bool { return depth == 0 && rest[0] == ',' })
		p := s
		if i >= 0 {
			p = s[:i]
		}
		if c := strings.IndexByte(p, '('); c >= 0 {
			p = p[:c]
		}
		out = append(out, strings.TrimSpace(p))
		if i < 0 {
			return out
		}
		s = s[i+1:]
	}
}

// indexOutside is the index of the first sub in s outside quotes, or -1.
func indexOutside(s, sub string) int {
	i, _ := scanOutside(s, func(rest string, _ int) bool { return strings.HasPrefix(rest, sub) })
	return i
}

// balanced reports s with every quote and parenthesis closed.
func balanced(s string) bool {
	_, closed := scanOutside(s, func(string, int) bool { return false })
	return closed
}

// scanOutside is the first index of s outside `…`, '…' and "…" where match
// holds for the rest of s and the parenthesis depth there, or -1. closed
// reports, for -1, a scan that ended with every quote and parenthesis
// closed; a ")" without its "(" ends the scan at once with -1, false.
func scanOutside(s string, match func(rest string, depth int) bool) (i int, closed bool) {
	var quote byte
	depth := 0
	for i = 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case strings.IndexByte("`'\"", c) >= 0:
			quote = c
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth < 0 {
				return -1, false
			}
		case match(s[i:], depth):
			return i, true
		}
	}
	return -1, quote == 0 && depth == 0
}
