package gateway

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// pathEvalPolicy is a snapshot with p1 only ["~/upload/**"] for writes and
// p2 deny ["/etc/**"] for any access.
func pathEvalPolicy(t *testing.T, m ids) *Policy {
	t.Helper()
	only, onlyText := pathRule(m, "p1", "only", "", "~/upload/**")
	only.Access = "write"
	deny, denyText := pathRule(m, "p2", "deny", "", "/etc/**")
	return pathsPolicy(t, m, "v1", pathsPolicies+onlyText+denyText, only, deny)
}

func ref(path string, access shellclass.Access) []shellclass.PathRef {
	return []shellclass.PathRef{{Path: path, Access: access}}
}

func TestPathEvalHome(t *testing.T) {
	m := ids{}
	p := pathEvalPolicy(t, m)
	p1, p2 := m["p1"].String(), m["p2"].String()
	for _, tc := range []struct {
		name          string
		refs          []shellclass.PathRef
		home          string
		hits, outside []string
	}{
		{"inside the only folder", ref("/home/a/upload/x", shellclass.AccessWrite), "/home/a", nil, nil},
		{"write outside the only folder", ref("/home/a/x", shellclass.AccessWrite), "/home/a", nil, []string{p1}},
		{"read outside a write-only rule", ref("/home/a/x", shellclass.AccessRead), "/home/a", nil, nil},
		{"deny rule hit", ref("/etc/x", shellclass.AccessRead), "/home/a", []string{p2}, nil},
		{"no home: ~ is not expanded", ref("/home/a/upload/x", shellclass.AccessWrite), "", nil, []string{p1}},
	} {
		hits, outside := p.PathEval(tc.refs, tc.home, false)
		assert.Equal(t, tc.hits, hits, tc.name)
		assert.Equal(t, tc.outside, outside, tc.name)
	}
}

func TestPathEvalNoRules(t *testing.T) {
	p := pathsPolicy(t, ids{}, "v1", pathsPolicies)
	for _, unresolved := range []bool{false, true} {
		hits, outside := p.PathEval(ref("/etc/x", shellclass.AccessWrite), "/home/a", unresolved)
		assert.Nil(t, hits)
		assert.Nil(t, outside)
	}
	var none *Policy
	hits, outside := none.PathEval(ref("/etc/x", shellclass.AccessWrite), "/home/a", true)
	assert.Nil(t, hits, "no snapshot: no rules")
	assert.Nil(t, outside)
}

// Ruling G4: an op the gateway cannot place is outside every only rule, even
// with its known paths inside; deny rules still hit on those paths only.
func TestPathEvalUnresolved(t *testing.T) {
	m := ids{}
	p := pathEvalPolicy(t, m)
	p1, p2 := m["p1"].String(), m["p2"].String()

	hits, outside := p.PathEval(ref("/home/a/upload/x", shellclass.AccessWrite), "/home/a", true)
	assert.Nil(t, hits)
	assert.Equal(t, []string{p1}, outside, "unresolved: outside the only rule")
	hits, outside = p.PathEval(nil, "/home/a", true)
	assert.Nil(t, hits, "no path: no deny rule hit")
	assert.Equal(t, []string{p1}, outside, "an op without paths is outside the only rule")
	hits, _ = p.PathEval(ref("/etc/x", shellclass.AccessRead), "/home/a", true)
	assert.Equal(t, []string{p2}, hits, "deny rules still hit")
}
