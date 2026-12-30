package domainname_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/domainname"
)

func TestValid(t *testing.T) {
	label := strings.Repeat("a", 63)
	longest := label + "." + label + "." + label + "." + strings.Repeat("b", 61) // 253 bytes
	for name, d := range map[string]string{
		"two labels":         "corp.example",
		"digits and hyphens": "a-1.b2.example",
		"punycode":           "xn--e1afmkfd.example",
		"label of 63":        label + ".example",
		"253 bytes":          longest,
	} {
		assert.True(t, domainname.Valid(d), name)
	}
	for name, d := range map[string]string{
		"empty":           "",
		"one label":       "example",
		"empty label":     "a..example",
		"leading dot":     ".example.com",
		"trailing dot":    "example.com.",
		"leading hyphen":  "-a.example",
		"trailing hyphen": "a-.example",
		"label of 64":     label + "a.example",
		"254 bytes":       longest + "b",
		"upper case":      "Example.com",
		"underscore":      "a_b.example",
		"wildcard":        "*.example",
		"non-ascii":       "пример.example",
		"with port":       "corp.example:443",
		"inner space":     "a b.example",
	} {
		assert.False(t, domainname.Valid(d), name)
	}
}

func TestOfEmail(t *testing.T) {
	for email, want := range map[string]string{
		"bob@corp.example.test": "corp.example.test", `"a@b"@corp.example.test`: "corp.example.test",
		"bob@corp.example.test.": "corp.example.test", "bob@bücher.example.test": "xn--bcher-kva.example.test",
		"bob@": "", "bob": "", "": "",
	} {
		assert.Equal(t, want, domainname.OfEmail(email), email)
	}
}
