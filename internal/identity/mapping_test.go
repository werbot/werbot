package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestApplyMapping(t *testing.T) {
	ops, dev, sec := uuid.New(), uuid.New(), uuid.New()
	claims := map[string][]string{"groups": {"ops", "dev"}, "dept": {"eng"}}
	teamRules := []ClaimMapping{
		{Claim: "groups", Regex: "ops", TeamID: &ops},
		{Claim: "groups", Regex: "op", TeamID: &dev}, // anchored: "op" does not match "ops"
		{Claim: "dept", Regex: "sec|security", TeamID: &sec},
	}

	teams, role := ApplyMapping(teamRules, claims)
	assert.Equal(t, map[uuid.UUID]bool{ops: true, dev: false, sec: false}, teams)
	assert.Empty(t, role, "no role rules: the role stays")

	roles := []ClaimMapping{{Claim: "groups", Regex: "dev", Role: "member"}, {Claim: "groups", Regex: "o.s", Role: "admin"}}
	_, role = ApplyMapping(roles, claims)
	assert.Equal(t, "admin", role, "the highest matching role")

	_, role = ApplyMapping(roles, map[string][]string{"groups": {"sales"}})
	assert.Equal(t, "member", role, "role rules without a match give member")

	_, role = ApplyMapping([]ClaimMapping{{Claim: "groups", Regex: "(", Role: "admin"}}, claims)
	assert.Equal(t, "member", role, "a regex that does not compile matches nothing")

	_, role = ApplyMapping([]ClaimMapping{{Claim: "groups", Regex: "x)|(.*", Role: "admin"}}, claims)
	assert.Equal(t, "member", role, "a regex that compiles only inside the anchors matches nothing")
	_, err := MappingRegexp("x)|(.*")
	assert.Error(t, err, "refused at save as well")

	_, role = ApplyMapping([]ClaimMapping{{Claim: "groups", Regex: ".*", Role: "admin"}}, map[string][]string{"dept": {"eng"}})
	assert.Equal(t, "member", role, "a claim the user lacks matches nothing")
}
