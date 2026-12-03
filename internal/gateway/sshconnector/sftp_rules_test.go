package sshconnector

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireMissing checks that path does not exist.
func requireMissing(t *testing.T, path string) {
	t.Helper()
	_, err := os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "%s was created", path)
}

func mkdirs(t *testing.T, home string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		require.NoError(t, os.MkdirAll(filepath.Join(home, d), 0o700))
	}
}

// TestSFTPOnlyRuleDeniesWriteOutside: an only rule on writes refuses an
// upload outside its folder with the rule's message and logs the denial;
// an upload inside passes.
func TestSFTPOnlyRuleDeniesWriteOutside(t *testing.T) {
	rule, text := pathRule("only", "uploads only", "~/upload/**")
	e := newSFTPEnv(t, text, rule)
	mkdirs(t, e.home, "upload")
	e.start(e.hooks())
	requireDenied(t, e.c.Put("x", []byte("x"), 1024), "uploads only")
	requireMissing(t, filepath.Join(e.home, "x"))
	require.NoError(t, e.c.Put("upload/x", []byte("x"), 1024))
	require.NoError(t, e.end())
	lines := recLines(e.rec)
	require.True(t, hasLine(lines, "open "+filepath.Join(e.home, "x")+" [write] deny [path:"+rule.GetId()+"] err=uploads only"), "%q", lines)
}

// TestSFTPHomeTildeRule: "~" in a rule is the target login's home; an
// absolute and a "~" deny rule both refuse a relative path under them, and
// an only rule on "~/upload/**" passes an absolute path inside it.
func TestSFTPHomeTildeRule(t *testing.T) {
	for _, glob := range []string{"<home>/secret/**", "~/secret/**"} {
		t.Run(glob, func(t *testing.T) {
			e := newSFTPEnv(t, "")
			rule, text := pathRule("deny", "no secret", filepath.Join(e.home, "secret", "**"))
			if glob[0] == '~' {
				rule, text = pathRule("deny", "no secret", glob)
			}
			e.setPolicy(text, rule)
			mkdirs(t, e.home, "secret")
			e.start(e.hooks())
			requireDenied(t, e.c.Put("secret/x", []byte("x"), 1024), "no secret")
			requireMissing(t, filepath.Join(e.home, "secret", "x"))
			require.NoError(t, e.end())
		})
	}
	rule, text := pathRule("only", "uploads only", "~/upload/**")
	e := newSFTPEnv(t, text, rule)
	mkdirs(t, e.home, "upload")
	e.start(e.hooks())
	require.NoError(t, e.c.Put(filepath.Join(e.home, "upload", "x"), []byte("x"), 1024))
	require.NoError(t, e.end())
}

// TestSFTPLinkOutsideDenied: a write through a symlink inside the allowed
// folder to a directory outside it is refused; nothing is created outside.
func TestSFTPLinkOutsideDenied(t *testing.T) {
	rule, text := pathRule("only", "uploads only", "~/upload/**")
	e := newSFTPEnv(t, text, rule)
	mkdirs(t, e.home, "upload", "outside")
	require.NoError(t, os.Symlink(filepath.Join(e.home, "outside"), filepath.Join(e.home, "upload", "l")))
	e.start(e.hooks())
	requireDenied(t, e.c.Put("upload/l/x", []byte("x"), 1024), "uploads only")
	requireMissing(t, filepath.Join(e.home, "outside", "x"))
	require.NoError(t, e.end())
}

// TestSFTPHardlinkChecksBothPaths: a hard link from outside the only
// folder into it is refused; the link is not created.
func TestSFTPHardlinkChecksBothPaths(t *testing.T) {
	rule, text := pathRule("only", "uploads only", "~/upload/**")
	e := newSFTPEnv(t, text, rule)
	mkdirs(t, e.home, "upload", "outside")
	require.NoError(t, os.WriteFile(filepath.Join(e.home, "outside", "f"), []byte("x"), 0o600))
	e.start(e.hooks())
	requireDenied(t, e.c.Hardlink("outside/f", "upload/f"), "uploads only")
	requireMissing(t, filepath.Join(e.home, "upload", "f"))
	require.NoError(t, e.end())
}

// TestSFTPRuleAppliesMidSession: a rule of a new snapshot applies to the
// next op of an open session.
func TestSFTPRuleAppliesMidSession(t *testing.T) {
	e := newSFTPEnv(t, "")
	mkdirs(t, e.home, "upload")
	e.start(e.hooks())
	require.NoError(t, e.c.Put("upload/a", []byte("a"), 1024))
	rule, text := pathRule("deny", "uploads closed", "~/upload/**")
	e.setPolicy(text, rule)
	requireDenied(t, e.c.Put("upload/b", []byte("b"), 1024), "uploads closed")
	requireMissing(t, filepath.Join(e.home, "upload", "b"))
	require.NoError(t, e.end())
}

// TestSFTPUnknownExtensionOnlyRule: an extension the gateway cannot place
// is outside every only rule (Ruling G4) and never reaches the target;
// without path rules it passes as opaque.
func TestSFTPUnknownExtensionOnlyRule(t *testing.T) {
	rule, text := pathRule("only", "uploads only", "~/upload/**")
	e := newSFTPEnv(t, text, rule)
	e.start(e.hooks())
	requireDenied(t, e.c.Extended("x-unknown@example.com"), "uploads only")
	require.NoError(t, e.end())
	require.True(t, hasLine(recLines(e.rec), "x-unknown@example.com [opaque] deny [path:"+rule.GetId()+"]"), "%q", recLines(e.rec))

	e = newSFTPEnv(t, "")
	e.start(e.hooks())
	err := e.c.Extended("x-unknown@example.com")
	require.Error(t, err)
	require.NotEqual(t, uint32(3), statusCode(err), "the target never answered the extension")
	require.NoError(t, e.end())
}
