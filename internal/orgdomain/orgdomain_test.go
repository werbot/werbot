package orgdomain_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/domainname"
)

func TestNormalize(t *testing.T) {
	label := strings.Repeat("a", 63)
	// 235 bytes: with "_werbot-challenge." the 253 bytes of a DNS name.
	longest := label + "." + label + "." + label + "." + strings.Repeat("b", 43)
	for in, want := range map[string]string{
		"acme.test":            "acme.test",
		"acme.test.":           "acme.test", // one domain with and without the root dot
		"Acme.TEST.":           "acme.test",
		"XN--E1AFMKFD.example": "xn--e1afmkfd.example",
		longest:                longest,
		"notgmail.com":         "notgmail.com",
		"gmail.com.acme.test":  "gmail.com.acme.test",
	} {
		got, err := orgdomain.Normalize(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got)
		got, err = orgdomain.Normalize(" \t" + in + " \n")
		require.NoError(t, err, in)
		assert.Equal(t, want, got, "trimmed")
	}

	const ascii, invalid, public = "domain must be ASCII (punycode)", "invalid domain", "public email domain cannot be verified"
	for in, text := range map[string]string{
		"":                     invalid,
		".":                    invalid,
		"acme":                 invalid,
		"acme..test":           invalid,
		"acme.test..":          invalid,
		".acme.test":           invalid,
		"-acme.test":           invalid,
		"acme-.test":           invalid,
		"acme .test":           invalid,
		"*.acme.test":          invalid,
		"user@acme.test":       invalid,
		label + "a.test":       invalid,
		longest + "b":          invalid, // no room for the challenge name
		"пример.test":          ascii,
		"\u212Aaufhaus.test":   ascii, // the Kelvin sign, whose lower case is an ASCII k
		"acme\u3002test":       ascii, // the ideographic full stop
		"gmail.com":            public,
		"Gmail.com.":           public,
		"eu.gmail.com":         public,
		"deep.eu.mail.ru":      public,
		"mailbox.t-online.de.": public,
	} {
		got, err := orgdomain.Normalize(in)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, in)
		assert.ErrorContains(t, err, text, in)
		assert.Empty(t, got, in)
	}
}

// TestPublicListWellFormed: every line of public.txt is a comment or a valid
// domain, none twice, and IsPublic knows it and its subdomains.
func TestPublicListWellFormed(t *testing.T) {
	raw, err := os.ReadFile("public.txt")
	require.NoError(t, err)
	seen := map[string]bool{}
	for line := range strings.Lines(string(raw)) {
		d := strings.TrimSuffix(line, "\n")
		if d == "" || strings.HasPrefix(d, "#") {
			continue
		}
		assert.True(t, domainname.Valid(d), "%q", d)
		assert.False(t, seen[d], "%s twice", d)
		seen[d] = true
		assert.True(t, orgdomain.IsPublic(d), d)
		assert.True(t, orgdomain.IsPublic("eu."+d), d)
		assert.False(t, orgdomain.IsPublic("x"+d), "x%s is another domain", d)
	}
	assert.Len(t, seen, 46)
	assert.False(t, orgdomain.IsPublic("acme.test"))
}
