package orgdomain_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/orgdomain"
)

// tokenRE is what a token looks like: 32 random bytes in base64url.
var tokenRE = regexp.MustCompile(`\A[A-Za-z0-9_-]{43}\z`)

func TestParseTXT(t *testing.T) {
	const prefix = "werbot-verify="
	token := strings.Repeat("aZ0_-", 9)[:43]
	for name, rec := range map[string]string{
		"plain":       prefix + token,
		"outer space": " \t" + prefix + token + "\n",
	} {
		got, ok := orgdomain.ParseTXT(rec)
		assert.True(t, ok, name)
		assert.Equal(t, token, got, name)
	}
	for name, rec := range map[string]string{
		"empty":            "",
		"another record":   "v=spf1 -all",
		"no prefix":        token,
		"no token":         prefix,
		"short token":      prefix + token[1:],
		"long token":       prefix + token + "a",
		"bad character":    prefix + token[1:] + "+",
		"inner space":      prefix + " " + token,
		"upper case name":  "WERBOT-VERIFY=" + token,
		"two records":      prefix + token + " " + prefix + token,
		"text before":      "x " + prefix + token,
		"line after token": prefix + token + "\nx",
	} {
		got, ok := orgdomain.ParseTXT(rec)
		assert.False(t, ok, name)
		assert.Empty(t, got, name)
	}
}
