package secrets

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var validRefs = map[string]Ref{
	"vault://main/secret/app/db#password":           {Store: "main", Mount: "secret", Path: "app/db", Key: "password"},
	"vault://main/secret/app/db#password?version=3": {Store: "main", Mount: "secret", Path: "app/db", Key: "password", Version: 3},
	"vault://k8s-1/kv/a/b/c#user":                   {Store: "k8s-1", Mount: "kv", Path: "a/b/c", Key: "user"},
	"vault://m/kv.v2_x-y/p#key with space":          {Store: "m", Mount: "kv.v2_x-y", Path: "p", Key: "key with space"},
	"vault://m/s/p#k?version=2147483647":            {Store: "m", Mount: "s", Path: "p", Key: "k", Version: 2147483647},
}

var invalidRefs = []string{
	"",
	"vault:/main/s/p#k",
	"main/s/p#k",
	"//main/s/p#k",
	"aws://main/s/p#k",
	"vault://Main/s/p#k",
	"vault://main/s/p",
	"vault://main/s/p#",
	"vault://main/s#k",
	"vault://main/s/#k",
	"vault://main//p#k",
	"vault:///s/p#k",
	"vault://main/s//p#k",
	"vault://main/s/p/#k",
	"vault://main/s/./p#k",
	"vault://main/s/a/../p#k",
	"vault://main/../p#k",
	"vault://main/./p#k",
	"vault://main/s/p#k?version=0",
	"vault://main/s/p#k?version=-1",
	"vault://main/s/p#k?version=+1",
	"vault://main/s/p#k?version=01",
	"vault://main/s/p#k?version=",
	"vault://main/s/p#k?version=2147483648",
	"vault://main/s/p#k?ver=1",
	"vault://main/s/p#k?1",
	"vault://main/s/p#k?=1",
	"vault://main/s/p#k?version=1&x=2",
	"vault://main/s/p#?version=1",
	"vault://main/s/a b#k",
	"vault://main/s/a\tb#k",
	"vault://main/s/a\x00b#k",
	"vault://main/s/a?b#k",
	"vault://main/s/p#k#x",
	"vault://main/s/p#k\x00",
	"vault://main/s/p#k\n",
	"vault://main/s/p\xff#k",
	"vault://" + strings.Repeat("a", 64) + "/s/p#k",
	"vault://main/" + strings.Repeat("m", 129) + "/p#k",
	"vault://main/s/" + strings.Repeat("p", 513) + "#k",
	"vault://main/s/p#" + strings.Repeat("k", 257),
	"vault://main/s/p#" + strings.Repeat("k", 1025-len("vault://main/s/p#")),
}

func TestParseRef(t *testing.T) {
	for s, want := range validRefs {
		got, err := ParseRef(s)
		require.NoError(t, err, s)
		assert.Equal(t, want, got, s)
	}
}

func TestParseRefLimits(t *testing.T) {
	for _, s := range []string{
		"vault://" + strings.Repeat("a", 63) + "/s/p#k",
		"vault://main/" + strings.Repeat("m", 128) + "/p#k",
		"vault://main/s/" + strings.Repeat("p", 512) + "#k",
		"vault://main/s/p#" + strings.Repeat("k", 256),
	} {
		_, err := ParseRef(s)
		assert.NoError(t, err, s)
	}
}

func TestParseRefRejects(t *testing.T) {
	for _, s := range invalidRefs {
		_, err := ParseRef(s)
		assert.ErrorIs(t, err, ErrNotFound, "%q", s)
	}
}

func TestRefStringRoundTrip(t *testing.T) {
	for s := range validRefs {
		r, err := ParseRef(s)
		require.NoError(t, err)
		assert.Equal(t, s, r.String())
		back, err := ParseRef(r.String())
		require.NoError(t, err)
		assert.Equal(t, r, back)
	}
}

func FuzzParseRef(f *testing.F) {
	for s := range validRefs {
		f.Add(s)
	}
	for _, s := range invalidRefs {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		r, err := ParseRef(s)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("ParseRef error does not wrap ErrNotFound: %v", err)
			}
			return
		}
		back, err := ParseRef(r.String())
		if err != nil || back != r {
			t.Fatalf("round trip of %q: %+v, %v", s, back, err)
		}
	})
}

// The store rules the server and the gateway share.
func TestStoreRules(t *testing.T) {
	for _, ok := range []string{"main", "k8s-1", strings.Repeat("a", 63)} {
		assert.True(t, ValidStoreName(ok), ok)
	}
	for _, bad := range []string{"", "Main", "a_b", strings.Repeat("a", 64)} {
		assert.False(t, ValidStoreName(bad), bad)
	}
	for _, ok := range []string{"secret", "kv.v2_x-y", "...", strings.Repeat("m", 128)} {
		assert.True(t, ValidMount(ok), ok)
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a b", strings.Repeat("m", 129)} {
		assert.False(t, ValidMount(bad), bad)
	}
	for _, ok := range []string{"", "team-a", "a/b.c/d_e", strings.Repeat("n", 64), strings.Repeat("n/", 127) + "nn"} {
		assert.True(t, ValidNamespace(ok), ok)
	}
	for _, bad := range []string{"/a", "a/", "a//b", "a/../b", ".", "a b", strings.Repeat("n", 65), strings.Repeat("n/", 128) + "n"} {
		assert.False(t, ValidNamespace(bad), bad)
	}
	for _, ok := range []string{"https://vault.example:8200", "http://10.0.0.1", "https://v.example/sub?x#y"} {
		assert.True(t, ValidAddress(ok), ok)
	}
	for _, bad := range []string{"", "vault.example", "unix:///run/vault.sock", "ftp://v.example", "https://", "https://u:p@v.example", "https://u@v.example", "://x"} {
		assert.False(t, ValidAddress(bad), bad)
	}
}
