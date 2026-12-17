package httpproxy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCanonicalPath(t *testing.T) {
	ok := []struct{ name, in, want string }{
		{"empty is the root", "", "/"},
		{"root", "/", "/"},
		{"dot segments and doubled slashes resolve", "/a//b/./c/../d", "/a/b/d"},
		{"one percent-decode", "/a%20b", "/a b"},
		{"trailing slash kept", "/x/", "/x/"},
		{"trailing dot keeps the slash", "/a/b/.", "/a/b/"},
		{"parent up to the root", "/a/..", "/"},
		{"encoded dots resolve", "/a/%2E%2e/b", "/b"},
		{"fragment dropped", "/a/b#frag", "/a/b"},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			got, valid := CanonicalPath(c.in)
			assert.True(t, valid)
			assert.Equal(t, c.want, got)
		})
	}
	// Each class of ambiguous input is refused.
	refused := []struct{ name, in string }{
		{"no leading slash", "a/b"},
		{"encoded separator lower hex", "/a%2fb"},
		{"encoded separator upper hex", "/a%2Fb"},
		{"raw backslash", `/a\b`},
		{"encoded backslash lower hex", "/a%5cb"},
		{"encoded backslash upper hex", "/a%5Cb"},
		{"encoded NUL", "/a%00b"},
		{"raw control character", "/a\tb"},
		{"encoded control character", "/a%0Ab"},
		{"encoded DEL", "/a%7Fb"},
		{"double encoding", "/a%252fb"},
		{"encoded fragment separator", "/a%23b"},
		{"double-encoded dot", "/%252e%252e/b"},
		{"invalid escape", "/a%zzb"},
		{"truncated escape", "/a%2"},
		{"above the root", "/../a"},
		{"encoded dots above the root", "/a/%2e%2e/%2e%2e/b"},
	}
	for _, c := range refused {
		t.Run(c.name, func(t *testing.T) {
			got, valid := CanonicalPath(c.in)
			assert.False(t, valid)
			assert.Empty(t, got)
		})
	}
}

func FuzzCanonicalPath(f *testing.F) {
	for _, s := range []string{"", "/", "/a//b/./c/../d", "/a%20b", "/x/", "/a%2fb", `/a\b`, "/../a", "/a%252fb", "/a#b", "/a%23b", "/%2e%2e/"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		p, ok := CanonicalPath(raw)
		if !ok {
			if p != "" {
				t.Fatalf("refused %q with path %q", raw, p)
			}
			return
		}
		if !canonical(p) {
			t.Fatalf("CanonicalPath(%q) = %q is not canonical", raw, p)
		}
		if again, ok := CanonicalPath(p); !ok || again != p {
			t.Fatalf("CanonicalPath is not idempotent: %q -> %q -> (%q, %v)", raw, p, again, ok)
		}
	})
}

// canonical reports whether p starts with "/" and has no empty, "." or
// ".." segment (but a trailing slash).
func canonical(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.Contains(p, "//") && !strings.Contains(p, "/./") &&
		!strings.Contains(p, "/../") && !strings.HasSuffix(p, "/.") && !strings.HasSuffix(p, "/..")
}
