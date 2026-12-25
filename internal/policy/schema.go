package policy

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/connector"
)

// sharedFields are the context fields of every action.
const sharedFields = "ip: ipaddr, country: String, weekday: Long, hour: Long, ip_blocked: Bool, port: Long, now: Long, cli_session_id: String, command: String, classes: Set<String>, approval_granted: Bool, paths: Set<String>, path_hits: Set<String>, path_outside: Set<String>, console: Bool, run_id: String, kind: String, mfa_age: Long, mfa_method: String, db_name: String, tables: Set<String>, write_tables: Set<String>, tool: String, args: {}, sftp_op: String"

const schemaHead = `namespace Werbot {
  entity Team;
  entity User in [Team];
  entity Agent { sponsor: User, status: String };
  entity Resource { name: String, type: String, agent_readonly: Bool, approval_classes: Set<String> } tags String;
  type Context = { ` + sharedFields + ` };
`

// Schema returns the Cedar schema with one action per action of every
// registered resource type; people and agents are principals of each. The
// query action of a type with QueryContext has its fields besides the
// shared ones.
func Schema() string {
	var b strings.Builder
	b.WriteString(schemaHead)
	for _, t := range connector.Types() {
		for _, a := range t.Actions {
			fmt.Fprintf(&b, "  action %q appliesTo { principal: [User, Agent], resource: [Resource], context: %s };\n", a, contextType(t, a))
		}
	}
	b.WriteString("}\n")
	return b.String()
}

// contextType is the context type of action a of t.
func contextType(t connector.Type, a string) string {
	if query, _ := t.QueryAction(); a != query || len(t.QueryContext) == 0 {
		return "Context"
	}
	var b strings.Builder
	b.WriteString("{ " + sharedFields)
	for _, name := range slices.Sorted(maps.Keys(t.QueryContext)) {
		fmt.Fprintf(&b, ", %s: %s", name, t.QueryContext[name])
	}
	b.WriteString(" }")
	return b.String()
}
