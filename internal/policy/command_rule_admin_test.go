package policy

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Rules with admin are stored, listed and compiled: a class rule gives a
// command the class and a deny rule on admin refuses it.
func TestCommandRuleAdmin(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	in := noRm(r)
	in.Name, in.Classes, in.Message = "no-admin", []string{"admin"}, "No admin"
	rule, err := e.svc.CreateCommandRule(e.ctx, e.org, in)
	require.NoError(t, err)
	class, err := e.svc.CreateClassRule(e.ctx, e.org, "adminctl", []string{"admin"})
	require.NoError(t, err)

	rules, err := e.svc.ListCommandRules(e.ctx, e.org)
	require.NoError(t, err)
	assert.Equal(t, []CommandRule{rule}, rules)
	classRules, err := e.svc.ListClassRules(e.ctx, e.org)
	require.NoError(t, err)
	assert.Equal(t, []ClassRule{class}, classRules)

	got, err := e.svc.TestCommand(e.ctx, e.org, e.owner, r, "ls", "", ip10, time.Time{})
	require.NoError(t, err)
	assert.True(t, got.Allow, "positive control")
	got, err = e.svc.TestCommand(e.ctx, e.org, e.owner, r, "adminctl users", "", ip10, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, []string{"admin"}, got.Classes)
	assert.Equal(t, Decision{Reasons: []string{"command:" + rule.ID.String()}, Message: "No admin"}, got.Decision)
}
