package sftpproxy

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// brief is "<name> <path>:<access>… <classes>" of each op.
func brief(ops []Op) []string {
	var out []string
	for _, op := range ops {
		s := op.Name
		for _, p := range op.Paths {
			s += " " + p.Path + ":" + string(p.Access)
		}
		out = append(out, fmt.Sprintf("%s %v", s, op.Classes))
	}
	return out
}

func sameOps(t *testing.T, got []Op, want ...string) {
	t.Helper()
	if b := brief(got); !reflect.DeepEqual(b, want) {
		t.Fatalf("ops:\n%q\nwant\n%q", b, want)
	}
}

// TestProxyResolvesAtTarget: the guard sees the paths the target resolved:
// relative paths from the home, a followed link at its target, an entry
// itself by its parent, a new file by its parent, a link target from the
// link's directory, and both paths of two-path ops.
func TestProxyResolvesAtTarget(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	h := s.home
	write(t, filepath.Join(h, "x"), nil)
	require.NoError(t, os.MkdirAll(filepath.Join(h, "in"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(h, "out"), 0o750))
	require.NoError(t, os.Symlink(filepath.Join(h, "out"), filepath.Join(h, "in", "l")))
	require.NoError(t, os.Symlink(filepath.Join(h, "out", "new"), filepath.Join(h, "in", "dangling")))

	require.NoError(t, s.c.Stat("x"))
	require.NoError(t, s.c.Stat("in/l"))
	require.NoError(t, s.c.Lstat("in/l"))
	hd, err := s.c.Open("in/new", sftptest.FlagWrite|sftptest.FlagCreat)
	require.NoError(t, err)
	require.NoError(t, s.c.Close(hd))
	hd, err = s.c.Open("in/dangling", sftptest.FlagWrite|sftptest.FlagCreat)
	require.NoError(t, err)
	require.NoError(t, s.c.Close(hd))
	require.NoError(t, s.c.Symlink("../out", "in/l2"))
	require.NoError(t, s.c.Rename("x", "in/y"))
	require.NoError(t, s.c.Hardlink("in/y", "in/z"))
	sameOps(t, g.checked(),
		"stat "+h+"/x:read [read]",
		"stat "+h+"/out:read [read]",
		"lstat "+h+"/in/l:read [read]",
		"open "+h+"/in/new:write [write]",
		"open "+h+"/out/new:write [write]",
		"symlink "+h+"/in/l2:write "+h+"/out:read [write]",
		"rename "+h+"/x:write "+h+"/in/y:write [write]",
		"hardlink@openssh.com "+h+"/in/y:write "+h+"/in/z:write [write]",
	)
}

// TestProxyUnresolvablePathDenied: a write through a link the target
// cannot follow (its target's parent is missing, Ruling R11) is denied
// without a decision, and nothing is created.
func TestProxyUnresolvablePathDenied(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	require.NoError(t, os.Mkdir(filepath.Join(s.home, "in"), 0o750))
	require.NoError(t, os.Symlink(filepath.Join(s.home, "nodir", "x"), filepath.Join(s.home, "in", "l")))
	_, err := s.c.Open("in/l", sftptest.FlagWrite|sftptest.FlagCreat)
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "path cannot be resolved"}, err)
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "path cannot be resolved"}, s.c.Put("in/l", []byte("x"), 1))
	if len(g.checked()) != 0 {
		t.Fatal("the guard was asked about an unresolved path")
	}
	if _, err := os.Stat(filepath.Join(s.home, "nodir")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the write through the link created its target")
	}
	line := refusedLine(`open "in/l"`, "[write]", "path cannot be resolved")
	sameLog(t, g, line, line)
}

// TestProxyMissingParent: a path under a missing directory is
// SSH_FX_NO_SUCH_FILE without a decision.
func TestProxyMissingParent(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	_, err := s.c.Open("nope/x", sftptest.FlagWrite|sftptest.FlagCreat)
	require.Equal(t, &sftptest.StatusError{Code: 2, Msg: "No such file"}, err)
	require.Equal(t, &sftptest.StatusError{Code: 2, Msg: "No such file"}, s.c.Mkdir("nope/x"))
	if len(g.checked()) != 0 {
		t.Fatal("the guard was asked about a path under a missing directory")
	}
	sameLog(t, g) // no rule refused it: no deny line
}

// TestProxyRejectsUnsafePaths: a client path or a target result with NUL,
// a control character, invalid UTF-8 or more than 4096 bytes (Ruling G5),
// and a target result that is not absolute and clean, is denied without a
// decision; the target gets no request for a bad client path.
func TestProxyRejectsUnsafePaths(t *testing.T) {
	results := map[string]string{"ctl": "/home/u/a\x01b", "rel": "home/u/rel", "unclean": "/home/u/../etc", "long": "/" + strings.Repeat("a", 4096)}
	target, f := startFake(t, 3, func(p packet, r request) []packet {
		if res, ok := results[strings.Join(r.paths, " ")]; ok && p.typ == typeRealpath {
			return []packet{namePacket(p.id, res)}
		}
		return fakeFS(p, r)
	})
	g := &fakeGuard{}
	s := run(t, g, target, "/home/u")
	s.open(t)
	unsafe := []string{
		"a\x00/x", "a\x01", "a\x7f", "a\u0085", "\xff", strings.Repeat("a", 4097),
		"a\u200e", "a\u200f", "a\u202a", "a\u202e", "a\u2066", "a\u2069", "a\u2028", "a\u2029", "a\u061c", // bidi, separators
	}
	for _, p := range unsafe {
		require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "path cannot be resolved"}, s.c.Remove(p))
	}
	if reqs := f.requests(); !reflect.DeepEqual(reqs, []string{"16 ."}) {
		t.Fatalf("target got %q, want only the home REALPATH", reqs)
	}
	for name := range results {
		require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "path cannot be resolved"}, s.c.Stat(name))
	}
	if len(g.checked()) != 0 {
		t.Fatal("the guard was asked about an unsafe path")
	}
	if n := g.lines(refusedLine("remove", "[destructive]", "path cannot be resolved")); n != len(unsafe) {
		t.Fatalf("%d deny lines without a path for unsafe client paths, want %d", n, len(unsafe))
	}
	for name := range results {
		if g.lines(refusedLine(`stat "`+name+`"`, "[read]", "path cannot be resolved")) != 1 {
			t.Fatalf("no deny line with the quoted client path for target result %q", name)
		}
	}
	require.NoError(t, s.c.Stat(strings.Repeat("a", 4096-len("/home/u/"))))
}

// TestProxyNoLexicalDotDot: ".." after a link is resolved by the target
// after following the link (Ruling G6), not folded by the gateway.
func TestProxyNoLexicalDotDot(t *testing.T) {
	base := newHome(t)
	home := filepath.Join(base, "home")
	write(t, filepath.Join(home, "in", "victim"), []byte("in"))
	write(t, filepath.Join(base, "outside", "victim"), []byte("outside"))
	require.NoError(t, os.Mkdir(filepath.Join(base, "outside", "sub"), 0o750))
	require.NoError(t, os.Symlink(filepath.Join(base, "outside", "sub"), filepath.Join(home, "in", "l")))
	g := &fakeGuard{decide: denyIf(func(Op) bool { return true }, "no")}
	s := startProxy(t, g, home)
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "no"}, s.c.Remove("in/l/../victim"))
	sameOps(t, g.checked(), "remove "+base+"/outside/victim:write [destructive]")
}

// TestProxyHandleOpsChecked: ops on a handle that change or read the file
// are decided on the handle's path with their own access; a handle the
// gateway did not see open is refused; READ, WRITE and CLOSE are not
// decided.
func TestProxyHandleOpsChecked(t *testing.T) {
	g := &fakeGuard{decide: denyIf(func(op Op) bool { return op.Name == "fsetstat" }, "read only")}
	s := startProxy(t, g, newHome(t))
	a := filepath.Join(s.home, "a")
	write(t, a, []byte("0123456789"))
	ha, err := s.c.Open("a", sftptest.FlagRead)
	require.NoError(t, err)
	hb, err := s.c.Open("b", sftptest.FlagWrite|sftptest.FlagCreat)
	require.NoError(t, err)
	n := len(g.checked())
	_, err = s.c.ReadAt(ha, 0, 4)
	require.NoError(t, err)
	require.NoError(t, s.c.WriteAt(hb, 0, []byte("x")))
	if len(g.checked()) != n {
		t.Fatal("READ or WRITE reached the guard")
	}
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "read only"}, s.c.Chmod(ha, 0o400))
	if fi, _ := os.Stat(a); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v after a denied fsetstat", fi.Mode())
	}
	require.NoError(t, s.c.Extended("fsync@openssh.com", hb))
	require.NoError(t, s.c.Extended("copy-data", ha, uint64(0), uint64(0), hb, uint64(0)))
	require.Equal(t, &sftptest.StatusError{Code: 4, Msg: "invalid handle"}, s.c.Chmod("nope", 0o400))
	if g.lines(refusedLine(`fsetstat "nope"`, "[write]", "invalid handle")) != 1 {
		t.Fatal("no deny line for an unknown handle")
	}
	require.NoError(t, s.c.Close(ha))
	require.NoError(t, s.c.Close(hb))
	sameOps(t, g.checked()[n:],
		"fsetstat "+a+":write [write]",
		"fsync@openssh.com "+s.home+"/b:write [write]",
		"copy-data "+a+":read "+s.home+"/b:write [read write]",
	)
}

// rawStatus sends a request through the client and returns its STATUS code.
func rawStatus(t *testing.T, s *session, p []byte) uint32 {
	t.Helper()
	typ, body, err := s.c.Raw(p)
	require.NoError(t, err)
	if typ != typeStatus || len(body) < 8 {
		t.Fatalf("reply %d, want STATUS", typ)
	}
	return binary.BigEndian.Uint32(body[4:8])
}

// TestProxyTrailingSlash: an op on an entry itself through a path ending
// in "/" is decided on the entry and on what the target reaches following
// it (Ruling T5-b); a dangling link there is unresolvable.
func TestProxyTrailingSlash(t *testing.T) {
	base := newHome(t)
	home, out := filepath.Join(base, "home"), filepath.Join(base, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "in"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(out, "sub"), 0o750))
	require.NoError(t, os.Symlink(filepath.Join(out, "sub"), filepath.Join(home, "in", "l")))
	require.NoError(t, os.Symlink(filepath.Join(base, "nodir", "x"), filepath.Join(home, "in", "dl")))
	g := &fakeGuard{decide: denyIf(func(op Op) bool {
		return slices.ContainsFunc(op.Paths, func(r shellclass.PathRef) bool { return strings.HasPrefix(r.Path, out) })
	}, "outside")}
	s := startProxy(t, g, home)
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "outside"}, s.c.Extended("lsetstat@openssh.com", "in/l/", uint32(0)))
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "outside"}, s.c.Lstat("in/l/"))
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "outside"}, s.c.Mkdir("in/l/"))
	if code := rawStatus(t, s, cat([]byte{typeRmdir}, u32(7), str("in/l/"))); code != fxPermissionDenied {
		t.Fatalf("rmdir: status %d, want 3", code)
	}
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "outside"}, s.c.Extended("posix-rename@openssh.com", "in/l/", "in/m"))
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "outside"}, s.c.Remove("in/l/"))
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "path cannot be resolved"}, s.c.Extended("lsetstat@openssh.com", "in/dl/", uint32(0)))
	require.NoError(t, s.c.Mkdir("in/new/"))
	if _, err := os.Stat(filepath.Join(out, "sub")); err != nil {
		t.Fatal("an op through the link changed the outside directory")
	}
	h, o := home+"/in/", out+"/sub"
	sameOps(t, g.checked(),
		"lsetstat@openssh.com "+h+"l:write "+o+":write [write]",
		"lstat "+h+"l:read "+o+":read [read]",
		"mkdir "+h+"l:write "+o+":write [write]",
		"rmdir "+h+"l:write "+o+":write [destructive]",
		"posix-rename@openssh.com "+h+"l:write "+o+":write "+h+"m:write [write]",
		"remove "+h+"l:write "+o+":write [destructive]",
		"mkdir "+h+"new:write [write]",
	)
	if g.lines("posix-rename@openssh.com "+h+"l/ [= "+o+"] -> "+h+"m [write] deny bytes=0 sha= err=outside") != 1 {
		t.Fatalf("no deny line with the followed path in brackets (Ruling T5-d): %q", g.logged())
	}
}
