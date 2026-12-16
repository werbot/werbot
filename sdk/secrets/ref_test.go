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
	for s := range validSchemeRefs {
		f.Add(s)
	}
	for _, s := range invalidSchemeRefs {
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

// validSchemeRefs use the "fake" scheme TestMain registers.
var validSchemeRefs = map[string]Ref{
	"fake://main/a/b#k?version=AWSPREVIOUS": {Scheme: "fake", Store: "main", Path: "a/b", Key: "k", VersionID: "AWSPREVIOUS"},
	"fake://main/arn:aws:secretsmanager:eu-west-1:123456789012:secret:db-AbCd": {
		Scheme: "fake", Store: "main", Path: "arn:aws:secretsmanager:eu-west-1:123456789012:secret:db-AbCd",
	},
	"fake://main/secret/app/db#password":               {Scheme: "fake", Store: "main", Path: "secret/app/db", Key: "password"},
	"fake://k8s-1/p":                                   {Scheme: "fake", Store: "k8s-1", Path: "p"},
	"fake://m/p?version=3":                             {Scheme: "fake", Store: "m", Path: "p", VersionID: "3"},
	"fake://m/p#key with space?version=a.b_c:d-e":      {Scheme: "fake", Store: "m", Path: "p", Key: "key with space", VersionID: "a.b_c:d-e"},
	"fake://m/p#k?version=" + strings.Repeat("v", 128): {Scheme: "fake", Store: "m", Path: "p", Key: "k", VersionID: strings.Repeat("v", 128)},
}

var invalidSchemeRefs = []string{
	"nope://main/p",
	"Fake://main/p",
	"1ake://main/p",
	"fake0123456789abc://main/p",
	"://main/p",
	"fake:/main/p",
	"fake://Main/p",
	"fake://main/",
	"fake://main",
	"fake:///p",
	"fake://main//p",
	"fake://main/./p",
	"fake://main/a/../p",
	"fake://main/a b",
	"fake://main/p\xff",
	"fake://main/p#",
	"fake://main/p#k#x",
	"fake://main/p#k\x00",
	"fake://main/p?version=",
	"fake://main/p?version=a/b",
	"fake://main/p?version=a#k",
	"fake://main/p?ver=1",
	"fake://main/p?version=1&x=2",
	"fake://main/p#k?version=" + strings.Repeat("v", 129),
	"fake://" + strings.Repeat("a", 64) + "/p",
	"fake://main/" + strings.Repeat("p", 513),
	"fake://main/p#" + strings.Repeat("k", 257),
	"fake://main/p#" + strings.Repeat("k", 1025-len("fake://main/p#")),
}

func TestParseRefSchemes(t *testing.T) {
	for s, want := range validSchemeRefs {
		got, err := ParseRef(s)
		require.NoError(t, err, s)
		assert.Equal(t, want, got, s)
	}
}

func TestParseRefRejectsSchemes(t *testing.T) {
	for _, s := range invalidSchemeRefs {
		_, err := ParseRef(s)
		assert.ErrorIs(t, err, ErrNotFound, "%q", s)
	}
	for _, s := range invalidRefs {
		_, err := ParseRef(s)
		assert.ErrorIs(t, err, ErrNotFound, "%q", s)
	}
}

// The vault grammar does not depend on the registry, and a vault reference
// keeps Scheme "" (Ruling C4).
func TestParseRefVaultUnchanged(t *testing.T) {
	isolate(t)
	for s, want := range validRefs {
		got, err := ParseRef(s)
		require.NoError(t, err, s)
		assert.Equal(t, want, got, s)
		assert.Empty(t, got.Scheme, s)
		assert.True(t, strings.HasPrefix(got.String(), "vault://"), s)
		named := got
		named.Scheme = "vault"
		back, err := ParseRef(named.String())
		assert.False(t, err == nil && back == named, "a Scheme vault ref does not round-trip: %q", s)
	}
}

func TestRefSchemeStringRoundTrip(t *testing.T) {
	for s := range validSchemeRefs {
		r, err := ParseRef(s)
		require.NoError(t, err)
		assert.Equal(t, s, r.String())
		back, err := ParseRef(r.String())
		require.NoError(t, err)
		assert.Equal(t, r, back)
	}
}

func TestRefPinned(t *testing.T) {
	assert.True(t, Ref{Version: 3}.Pinned())
	assert.True(t, Ref{Scheme: "fake", VersionID: "x"}.Pinned())
	assert.False(t, Ref{}.Pinned())
	assert.False(t, Ref{Scheme: "fake", Key: "k"}.Pinned())
}
