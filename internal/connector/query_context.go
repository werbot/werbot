package connector

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// queryZero are the Cedar types of Type.QueryContext with the zero value of
// a missing field; a given value has the same Go type.
var queryZero = map[string]any{
	"String":      "",
	"Bool":        false,
	"Long":        int64(0),
	"Set<String>": []string(nil),
}

// sharedContext are the context fields of every action (type Context of
// policy.Schema): a QueryContext may not name one.
var sharedContext = []string{
	"approval_granted", "args", "classes", "cli_session_id", "command", "console", "country", "db_name", "hour", "ip",
	"ip_blocked", "kind", "mfa_age", "mfa_method", "now", "path_hits", "path_outside", "paths", "port", "run_id",
	"sftp_op", "tables", "tool", "weekday", "write_tables",
}

var queryFieldRe = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)

// checkQuery returns why AgentPrimary or QueryContext of t is invalid; ""
// if they are valid.
func checkQuery(t Type) string {
	_, hasQuery := t.QueryAction()
	switch {
	case t.AgentPrimary && !hasQuery:
		return "AgentPrimary requires a query action"
	case len(t.QueryContext) > 0 && !hasQuery:
		return "QueryContext requires a query action"
	}
	for _, name := range slices.Sorted(maps.Keys(t.QueryContext)) {
		if msg := checkQueryField(name, t.QueryContext[name]); msg != "" {
			return msg
		}
	}
	return ""
}

func checkQueryField(name, typ string) string {
	if !queryFieldRe.MatchString(name) {
		return fmt.Sprintf("invalid query context field %q", name)
	}
	if slices.Contains(sharedContext, name) {
		return fmt.Sprintf("query context field %q is a shared context field", name)
	}
	if _, ok := queryZero[typ]; !ok {
		return fmt.Sprintf("query context field %q has unknown type %q", name, typ)
	}
	return ""
}

// QueryFields are the QueryContext fields of action with their values in
// query: string, bool, int64 or []string by the declared type, zero when
// missing. An action without QueryContext has none. A field the action does
// not declare or a value of another type is an error: the caller denies.
func QueryFields(action string, query map[string]any) (map[string]any, error) {
	var declared map[string]string
	if name, ok := strings.CutSuffix(action, ".query"); ok {
		t, _ := Lookup(name) // an unregistered type declares nothing
		declared = t.QueryContext
	}
	for name := range query {
		if _, ok := declared[name]; !ok {
			return nil, fmt.Errorf("query context: action %q has no field %q", action, name)
		}
	}
	if len(declared) == 0 {
		return nil, nil
	}
	fields := make(map[string]any, len(declared))
	for name, typ := range declared {
		fields[name] = queryZero[typ]
		v, ok := query[name]
		if !ok {
			continue
		}
		if reflect.TypeOf(v) != reflect.TypeOf(fields[name]) {
			return nil, fmt.Errorf("query context: field %q has a value of a wrong type", name)
		}
		fields[name] = v
	}
	return fields, nil
}
