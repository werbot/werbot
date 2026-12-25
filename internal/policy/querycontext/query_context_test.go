// Package querycontext tests policies on the query context fields of a
// type. It is a package of its own because the golden files of package
// policy list every registered type.
package querycontext

import (
	"net/netip"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/connector"
	_ "github.com/werbot/werbot/internal/connector/postgres"
	"github.com/werbot/werbot/internal/policy"
)

// fieldType is a type with a connect and a query action and fields.
func fieldType(name string, fields map[string]string) connector.Type {
	return connector.Type{Name: name, NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{name + ".connect", name + ".query"},
		Kinds: []connector.Kind{connector.KindHTTP}, QueryContext: fields}
}

func init() {
	connector.Register(fieldType("qtest", map[string]string{"verb": "String", "dry_run": "Bool", "size": "Long", "keys": "Set<String>"}))
}

func contextOf(t *testing.T, action string) resolved.RecordType {
	t.Helper()
	var s schema.Schema
	require.NoError(t, s.UnmarshalCedar([]byte(policy.Schema())))
	res, err := s.Resolve()
	require.NoError(t, err)
	a, ok := res.Actions[cedar.NewEntityUID("Werbot::Action", cedar.String(action))]
	require.True(t, ok, action)
	return a.AppliesTo.Context
}

func TestSchemaQueryContext(t *testing.T) {
	query, connect := contextOf(t, "qtest.query"), contextOf(t, "qtest.connect")
	want := map[cedar.String]resolved.IsType{"verb": resolved.StringType{}, "dry_run": resolved.BoolType{},
		"size": resolved.LongType{}, "keys": resolved.SetType{Element: resolved.StringType{}}}
	for name, typ := range want {
		assert.Equal(t, typ, query[name].Type, name)
		assert.False(t, query[name].Optional, name)
		assert.NotContains(t, connect, name)
		delete(query, name)
	}
	assert.Equal(t, connect, query, "a query action keeps every shared field")
	assert.Equal(t, connect, contextOf(t, "postgres.query"), "a type without QueryContext has the shared fields only")

	require.NoError(t, policy.ValidateCustom(`forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.verb == "delete" && context.size > 0 };`))
	require.Error(t, policy.ValidateCustom(`forbid (principal, action == Werbot::Action::"qtest.connect", resource) when { context.verb == "delete" };`))
	require.Error(t, policy.ValidateCustom(`forbid (principal, action, resource) when { context.verb == "delete" };`), "not every action has the field")
}

// A type cannot declare a field every action already has: the list of
// shared fields in package connector follows the schema.
func TestSharedContextFieldsReserved(t *testing.T) {
	shared := contextOf(t, "qtest.connect")
	require.NotEmpty(t, shared)
	for name := range shared {
		assert.PanicsWithValue(t, `connector: type "clash": query context field "`+string(name)+`" is a shared context field`,
			func() { connector.Register(fieldType("clash", map[string]string{string(name): "String"})) }, name)
	}
}

func TestAuthorizeQueryFields(t *testing.T) {
	user, res, custom := uuid.New(), uuid.New(), uuid.New()
	ps, _, err := policy.Compile(policy.Snapshot{
		Resources: []policy.SnapshotResource{{ID: res, Name: "q", Type: "qtest"}},
		Bindings:  []policy.SnapshotBinding{{ID: uuid.New(), SubjectType: "user", SubjectID: user, ResourceIDs: []uuid.UUID{res}}},
		CustomPolicies: []policy.SnapshotCustomPolicy{{ID: custom, Cedar: `
forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.verb == "delete" };
forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.dry_run };
forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.size > 10 };
forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.keys.contains("force") };`}},
	})
	require.NoError(t, err)
	decide := func(query map[string]any) policy.Decision {
		return ps.Authorize(policy.Request{UserID: user, ResourceID: res, Action: "qtest.query", Kind: "http",
			IP: netip.MustParseAddr("10.1.2.3"), Classes: []string{"read"}, Query: query})
	}
	d := decide(map[string]any{"verb": "get", "dry_run": false, "size": int64(-1), "keys": []string{"page"}})
	require.True(t, d.Allow, "%v", d.Reasons)
	d = decide(nil)
	assert.True(t, d.Allow, "missing fields are zero values: %v", d.Reasons)
	for reason, query := range map[string]map[string]any{
		"0": {"verb": "delete"}, "1": {"dry_run": true}, "2": {"size": int64(11)}, "3": {"keys": []string{"a", "force"}},
	} {
		d = decide(query)
		assert.False(t, d.Allow, reason)
		assert.Equal(t, []string{"custom:" + custom.String() + ":" + reason}, d.Reasons)
	}

	for name, query := range map[string]map[string]any{"wrong type": {"size": 1}, "undeclared": {"path": "/"}} {
		assert.Equal(t, policy.Decision{Reasons: []string{"error:query_context"}}, decide(query), name)
	}
	connect := policy.Request{UserID: user, ResourceID: res, Action: "qtest.connect", Kind: "http", IP: netip.MustParseAddr("10.1.2.3")}
	require.True(t, ps.Authorize(connect).Allow)
	connect.Query = map[string]any{"verb": "get"}
	assert.False(t, ps.Authorize(connect).Allow, "connect has no query fields")
}
