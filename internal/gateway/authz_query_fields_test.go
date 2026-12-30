package gateway

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/connector"
)

func init() {
	connector.Register(connector.Type{Name: "qtest", NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"qtest.connect", "qtest.query"},
		Kinds:        []connector.Kind{connector.KindHTTP},
		QueryContext: map[string]string{"verb": "String", "dry_run": "Bool", "size": "Long", "keys": "Set<String>"}})
}

// fieldPolicies permit everything and forbid by the query fields of qtest.
const fieldPolicies = `
@id("binding:b") permit (principal, action, resource);
@id("custom:verb") forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.verb == "delete" };
@id("custom:dry") forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.dry_run };
@id("custom:size") forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.size > 10 };
@id("custom:keys") forbid (principal, action == Werbot::Action::"qtest.query", resource) when { context.keys.contains("force") };`

// fieldCases are query fields and the reason that denies them; "": allowed.
var fieldCases = []struct {
	name, reason string
	query        map[string]any
}{
	{"other values", "", map[string]any{"verb": "get", "dry_run": false, "size": int64(-1), "keys": []string{"page"}}},
	{"missing fields are zero values", "", nil},
	{"string", "custom:verb", map[string]any{"verb": "delete"}},
	{"bool", "custom:dry", map[string]any{"dry_run": true}},
	{"long", "custom:size", map[string]any{"size": int64(11)}},
	{"set", "custom:keys", map[string]any{"keys": []string{"a", "force"}}},
	{"wrong type", "error:query_context", map[string]any{"size": 1}},
	{"undeclared field", "error:query_context", map[string]any{"path": "/"}},
}

// fieldRequest is a query of u1 on the qtest resource of fieldPolicies.
func fieldRequest(t *testing.T) (*Policy, AccessRequest) {
	t.Helper()
	m := newIDs("u1", "q")
	p := compileTest(t, m, fieldPolicies, nil, res{"q", "q", "qtest"})
	r, ok := p.Resource("q")
	require.True(t, ok)
	return p, AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: netip.MustParseAddr("10.1.2.3"), Kind: KindHTTP}
}

func checkFieldCases(t *testing.T, decide func(query map[string]any) Decision) {
	t.Helper()
	for _, tc := range fieldCases {
		d := decide(tc.query)
		assert.Equal(t, tc.reason == "", d.Allow, "%s: %v", tc.name, d.Reasons)
		if tc.reason != "" {
			assert.Equal(t, []string{tc.reason}, d.Reasons, tc.name)
		}
	}
}

func TestAuthorizeQueryFields(t *testing.T) {
	p, r := fieldRequest(t)
	require.True(t, p.Decide(r).Allow, "connect")
	r.Action, r.Classes = "qtest.query", []string{"read"}
	checkFieldCases(t, func(query map[string]any) Decision {
		r.Query = query
		return p.Decide(r)
	})
}

// The session PDP passes the query fields of an operation to the policy, and
// never those of its base request.
func TestSessionPDPQuery(t *testing.T) {
	p, base := fieldRequest(t)
	base.Query = map[string]any{"verb": "delete"}
	pdp := sessionPDP{policy: func() *Policy { return p }, base: base}
	checkFieldCases(t, func(query map[string]any) Decision {
		return pdp.Decide(AccessRequest{Action: "qtest.query", Classes: []string{"read"}, Query: query})
	})
}
