package connector

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queryType is a valid type with a query action and fields.
func queryType(name string, fields map[string]string) Type {
	t := valid(name)
	t.Actions = []string{name + ".connect", name + ".query"}
	t.QueryContext = fields
	return t
}

func TestRegisterQueryContextRules(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	assert.NotPanics(t, func() {
		Register(queryType("ok", map[string]string{"verb": "String", "dry_run": "Bool", "size": "Long", "keys": "Set<String>"}))
	})

	noQuery := queryType("a", map[string]string{"verb": "String"})
	noQuery.Actions = []string{"a.connect"}
	assert.PanicsWithValue(t, `connector: type "a": QueryContext requires a query action`, func() { Register(noQuery) })

	for name, tc := range map[string]struct{ field, typ, msg string }{
		"upper case":   {"Verb", "String", `invalid query context field "Verb"`},
		"empty":        {"", "String", `invalid query context field ""`},
		"digit":        {"verb2", "String", `invalid query context field "verb2"`},
		"too long":     {"abcdefghijklmnopqrstuvwxyzabcdefg", "String", `invalid query context field "abcdefghijklmnopqrstuvwxyzabcdefg"`},
		"shared field": {"kind", "String", `query context field "kind" is a shared context field`},
		"unknown type": {"verb", "Decimal", `query context field "verb" has unknown type "Decimal"`},
	} {
		assert.PanicsWithValue(t, `connector: type "b": `+tc.msg, func() { Register(queryType("b", map[string]string{tc.field: tc.typ})) }, name)
	}
}

func TestRegisterAgentPrimaryNeedsQuery(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	ok := queryType("ok", nil)
	ok.AgentPrimary = true
	assert.NotPanics(t, func() { Register(ok) })

	x := valid("x")
	x.AgentPrimary, x.Actions = true, []string{"x.connect"}
	assert.PanicsWithValue(t, `connector: type "x": AgentPrimary requires a query action`, func() { Register(x) })
}

func TestQueryFields(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	Register(queryType("q", map[string]string{"verb": "String", "dry_run": "Bool", "size": "Long", "keys": "Set<String>"}))
	Register(queryType("plain", nil))

	fields, err := QueryFields("q.query", nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"verb": "", "dry_run": false, "size": int64(0), "keys": []string(nil)}, fields, "missing values are zero")

	fields, err = QueryFields("q.query", map[string]any{"verb": "get", "dry_run": true, "size": int64(-1), "keys": []string{"a"}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"verb": "get", "dry_run": true, "size": int64(-1), "keys": []string{"a"}}, fields)

	for _, action := range []string{"q.connect", "plain.query", "absent.query", ""} {
		fields, err = QueryFields(action, nil)
		require.NoError(t, err, action)
		assert.Empty(t, fields, action)
		_, err = QueryFields(action, map[string]any{"verb": "get"})
		assert.EqualError(t, err, `query context: action "`+action+`" has no field "verb"`)
	}
	for name, v := range map[string]any{"size": 1, "verb": nil, "keys": "a", "dry_run": "true"} {
		_, err = QueryFields("q.query", map[string]any{name: v})
		assert.EqualError(t, err, `query context: field "`+name+`" has a value of a wrong type`)
	}
}
