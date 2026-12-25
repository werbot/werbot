package policy

import (
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/connector"
)

// databaseTypes are types without those agents reach with the primary
// credential: what the db_* baseline covers.
func databaseTypes(types []connector.Type) []connector.Type {
	return slices.DeleteFunc(slices.Clone(types), func(t connector.Type) bool { return t.AgentPrimary })
}

// writeL3Baseline opens the AgentPrimary types of types to agents: their http
// and stream sessions, with the resource info check before a stream (empty
// kind, no channel), and requests of exactly the read class; a request without
// classes is refused.
func writeL3Baseline(b *strings.Builder, types []connector.Type) {
	var connect, query []string
	for _, t := range types {
		if !t.AgentPrimary {
			continue
		}
		if c := t.Name + ".connect"; slices.Contains(t.Actions, c) {
			connect = append(connect, actionRef(c))
		}
		query = append(query, queryActions([]connector.Type{t})...)
	}
	baseline(b, "l3_connect", "permit", agentActions(connect), `when { ["http", "stream", ""].contains(context.kind) }`, len(connect) > 0)
	baseline(b, "l3_read", "permit", agentActions(query), `when { context.classes == ["read"] }`, len(query) > 0)
}

// writePresetApproval asks for an approval of a query whose classes contain
// one of the approval classes of its resource; has makes a missing attribute
// false, not an evaluation error.
func writePresetApproval(b *strings.Builder, types []connector.Type) {
	query := queryActions(types)
	if len(query) == 0 {
		return
	}
	b.WriteString("@id(\"preset:approval\")\n@obligation(\"approval\")\nforbid (principal, action in [" + strings.Join(query, ", ") + "], resource)\n" +
		"when { resource has approval_classes && context.classes.containsAny(resource.approval_classes) }\nunless { context.approval_granted };\n\n")
}
