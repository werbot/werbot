package oauth

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestMatchOrgHint: no hint, the caller's organization id or its name in any
// case match; everything else is refused with one text that does not repeat
// the hint. A hint that is an id, in any spelling, is never compared with a name.
func TestMatchOrgHint(t *testing.T) {
	type hintCase struct {
		hint, orgName string
		ok            bool
	}
	own, other := uuid.New(), uuid.New()
	cases := map[string]hintCase{
		"no hint":                      {"", "Acme", true},
		"own id":                       {own.String(), "Acme", true},
		"name":                         {"Acme", "Acme", true},
		"name in another case":         {"ЗАВОД acme", "Завод Acme", true},
		"another id":                   {other.String(), "Acme", false},
		"another name":                 {"Globex", "Acme", false},
		"part of the name":             {"Acm", "Acme", false},
		"name with a space":            {"Acme ", "Acme", false},
		"only spaces":                  {" ", "Acme", false},
		"organization not found":       {"Acme", "", false},
		"own name is the other org id": {other.String(), other.String(), false},
	}
	for spelling, spell := range map[string]func(string) string{
		"upper case": strings.ToUpper,
		"braces":     func(id string) string { return "{" + id + "}" },
		"urn":        func(id string) string { return "urn:uuid:" + id },
		"undashed":   func(id string) string { return strings.ReplaceAll(id, "-", "") },
	} {
		cases["own id, "+spelling] = hintCase{spell(own.String()), "Acme", true}
		cases["name is the other id, "+spelling] = hintCase{spell(other.String()), spell(other.String()), false}
	}
	for name, c := range cases {
		err := matchOrgHint(c.hint, own, c.orgName)
		if c.ok {
			assert.NoError(t, err, name)
			continue
		}
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
		assert.Equal(t, "organization mismatch: failed precondition", err.Error(), name)
	}
}
