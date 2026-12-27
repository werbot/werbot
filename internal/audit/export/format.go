package export

import (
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
type Format func(n Native, chain *Chain) (Record, error)

// FormatNative delivers the Native JSON as is.
func FormatNative(n Native, _ *Chain) (Record, error) {
	body, err := json.Marshal(n)
	if err != nil {
		return Record{}, fmt.Errorf("export: encode event %s: %w", n.ID, err)
	}
	return NewRecord(n, NameOf(n), SeverityOf(n), body), nil
}

// NewRecord is the record of n in a format: class is its OCSF class name or
// action, severity its OCSF severity_id.
func NewRecord(n Native, class string, severity int, body []byte) Record {
	return Record{ID: n.ID, OrgID: n.OrgID, Category: n.Category, Action: n.Action, Class: class, Time: n.Time, Severity: severity, Body: body}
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
	case n.Action == "session.deny", n.Action == "auth.mfa.fail", n.Action == "access.request.deny",
		n.Action == "access.request.limit", n.Action == "member.create.deny", DecisionOf(n) == "deny":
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

// OCSF class names of query events; ocsf names its classes with them.
const (
	ClassAPIActivity       = "api_activity"
	ClassDatastoreActivity = "datastore_activity"
	ClassFileHosting       = "file_hosting"
)

// NameOf is the syslog MSGID and OTLP EventName of the native and CEF
// formats: the action, or for a query event the OCSF class name of its kind
// (Ruling T5-b), at most 32 bytes. ocsf maps a query event to this class.
func NameOf(n Native) string {
	switch {
	case n.Query == nil:
		return cut(n.Action, 32)
	case n.Query.Kind == "file":
		return ClassFileHosting
	case n.Query.Kind == "tool_call", n.Target.ResourceType == "mcp":
		return ClassAPIActivity
	}
	return ClassDatastoreActivity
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
