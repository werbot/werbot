package gateway

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// The probe of QueryProfile holds every class shellclass has.
func TestAllClasses(t *testing.T) {
	assert.Len(t, allClasses, len(shellclass.Classes()))
	for _, c := range shellclass.Classes() {
		assert.Contains(t, allClasses, string(c))
	}

	m := newIDs("u1", "pg")
	p := compileTest(t, m, `permit (principal, action, resource);
@id("command:r1")
forbid (principal, action == Werbot::Action::"postgres.query", resource) when { context.classes.containsAny(["admin"]) };`, nil, res{"pg", "pg", "postgres"})
	r, ok := p.Resource("pg")
	assert.True(t, ok)
	got := p.QueryProfile(AccessRequest{User: User{ID: m["u1"]}, Resource: r, Action: "postgres.query", Kind: KindStream})
	assert.Equal(t, QueryProfile{Rules: true}, got, "a rule on admin alone needs the checks")
}
