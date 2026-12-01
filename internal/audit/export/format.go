package export

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Chain is the record_integrity hash chain of one sink: Prev is the hash of
// the last delivered event (empty before the first), PrevID its id. Only the
// OCSF format moves it.
type Chain struct {
	UID    string // sink id
	Prev   []byte // 32 bytes
	PrevID uuid.UUID
}

// Format turns one event into the record a sink delivers; it may move chain.
type Format func(e Event, chain *Chain) (Record, error)

// FormatNative delivers the Native JSON as is.
func FormatNative(e Event, _ *Chain) (Record, error) {
	n, err := ParseNative(e)
	if err != nil {
		return Record{}, err
	}
	return Record{ID: e.ID, Time: e.Time, Name: nameOf(n), Severity: SeverityOf(n), Body: e.Raw}, nil
}

// ParseNative decodes the Native of e; numbers of data stay exact.
func ParseNative(e Event) (Native, error) {
	var n Native
	d := json.NewDecoder(bytes.NewReader(e.Raw))
	d.UseNumber()
	if err := d.Decode(&n); err != nil {
		return Native{}, fmt.Errorf("export: decode event %s: %w", e.ID, err)
	}
	return n, nil
}

// OCSF severity_id values.
const (
	severityInformational = 1
	severityMedium        = 3
	severityHigh          = 4
)

// SeverityOf is the OCSF severity of n: High for a detection finding, Medium
// for a refusal or a failed MFA, else Informational.
func SeverityOf(n Native) int {
	switch {
	case IsFinding(n):
		return severityHigh
	case n.Action == "session.deny", n.Action == "auth.mfa.fail", n.Action == "access.request.deny", DecisionOf(n) == "deny":
		return severityMedium
	}
	return severityInformational
}

// findingActions are always detection findings.
var findingActions = []string{"agent.run.pause", "access.break_glass", "export.gap"}

// IsFinding reports whether n is an OCSF detection finding (2004): an agent
// run refused a secrets or egress operation, a paused run, a break-glass
// access or an export gap.
func IsFinding(n Native) bool {
	if n.Action == "session.deny" && n.Actor.AgentRunID != nil {
		classes, _ := n.Data["classes"].([]any)
		return slices.ContainsFunc(classes, func(c any) bool { return c == "secrets" || c == "egress" })
	}
	return slices.Contains(findingActions, n.Action)
}

// DecisionOf is the policy decision n records: the decision of a query event,
// "deny" for a refused session or command, else empty.
func DecisionOf(n Native) string {
	switch {
	case n.Query != nil:
		return n.Query.Decision
	case n.Action == "session.deny", n.Action == "session.command_denied":
		return "deny"
	}
	return ""
}

// nameOf is the syslog MSGID and OTLP EventName of the native and CEF
// formats: the action, or for a query event the OCSF class name of its kind
// (Ruling T5-b), at most 32 bytes. The ocsf class table agrees
// (TestOCSFQueryNamesMatchExport).
func nameOf(n Native) string {
	switch {
	case n.Query == nil:
		return cut(n.Action, 32)
	case n.Query.Kind == "file":
		return "file_hosting"
	case n.Query.Kind == "tool_call", n.Target.ResourceType == "mcp":
		return "api_activity"
	}
	return "datastore_activity"
}

// cut is s cut to at most n bytes on a rune boundary.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
