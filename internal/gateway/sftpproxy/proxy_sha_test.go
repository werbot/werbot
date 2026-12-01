package sftpproxy

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
)

// TestProxySHA256OnlySequential: a write or a read that skips or goes back
// has no sha256 (Ruling G12).
func TestProxySHA256OnlySequential(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	chunk := bytes.Repeat([]byte("w"), 10<<10)
	h, err := s.c.Open("w", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
	require.NoError(t, err)
	require.NoError(t, s.c.WriteAt(h, 0, chunk))
	require.NoError(t, s.c.WriteAt(h, 20<<10, chunk))
	require.NoError(t, s.c.Close(h))

	write(t, filepath.Join(s.home, "r"), bytes.Repeat([]byte("r"), 30<<10))
	h, err = s.c.Open("r", sftptest.FlagRead)
	require.NoError(t, err)
	for _, off := range []uint64{10 << 10, 0, 20 << 10} {
		_, err := s.c.ReadAt(h, off, 10<<10)
		require.NoError(t, err)
	}
	if _, err := s.c.ReadAt(h, 30<<10, 10<<10); !errors.Is(err, io.EOF) {
		t.Fatalf("read at the end: %v", err)
	}
	require.NoError(t, s.c.Close(h))
	sameLog(t, g,
		"open "+s.home+"/w [write] allow bytes=20480 sha= err=",
		"open "+s.home+"/r [read] allow bytes=30720 sha= err=",
	)
}

// TestProxySHA256RequiresEOF: a read that stops before the target answers
// EOF at the end of the bytes read has no sha256, even with every byte read
// (Ruling G12).
func TestProxySHA256RequiresEOF(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	data := bytes.Repeat([]byte("e"), 10<<10)
	write(t, filepath.Join(s.home, "f"), data)
	for _, n := range []uint32{1 << 10, 10 << 10} {
		h, err := s.c.Open("f", sftptest.FlagRead)
		require.NoError(t, err)
		_, err = s.c.ReadAt(h, 0, n)
		require.NoError(t, err)
		require.NoError(t, s.c.Close(h))
	}
	h, err := s.c.Open("f", sftptest.FlagRead) // EOF answered past the bytes read
	require.NoError(t, err)
	_, err = s.c.ReadAt(h, 0, 1<<10)
	require.NoError(t, err)
	if _, err := s.c.ReadAt(h, 20<<10, 1<<10); !errors.Is(err, io.EOF) {
		t.Fatalf("read past the end: %v", err)
	}
	require.NoError(t, s.c.Close(h))
	_, err = s.c.Get("f", 4<<10)
	require.NoError(t, err)
	sameLog(t, g,
		"open "+s.home+"/f [read] allow bytes=1024 sha= err=",
		"open "+s.home+"/f [read] allow bytes=10240 sha= err=",
		"open "+s.home+"/f [read] allow bytes=1024 sha= err=",
		"open "+s.home+"/f [read] allow bytes=10240 sha="+hexSum(data)+" err=",
	)
}

// TestProxySHA256WriteNeedsTrunc: a write into a file the open neither
// truncated nor created exclusively has no sha256 (Ruling G12).
func TestProxySHA256WriteNeedsTrunc(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	write(t, filepath.Join(s.home, "old"), bytes.Repeat([]byte("o"), 10<<10))
	data := []byte("new bytes")
	for _, c := range []struct {
		name   string
		pflags uint32
	}{
		{"old", sftptest.FlagWrite},
		{"old", sftptest.FlagWrite | sftptest.FlagCreat},
		{"excl", sftptest.FlagWrite | sftptest.FlagCreat | sftptest.FlagExcl},
		{"old", sftptest.FlagWrite | sftptest.FlagTrunc},
	} {
		h, err := s.c.Open(c.name, c.pflags)
		require.NoError(t, err)
		require.NoError(t, s.c.WriteAt(h, 0, data))
		require.NoError(t, s.c.Close(h))
	}
	sameLog(t, g,
		"open "+s.home+"/old [write] allow bytes=9 sha= err=",
		"open "+s.home+"/old [write] allow bytes=9 sha= err=",
		"open "+s.home+"/excl [write] allow bytes=9 sha="+hexSum(data)+" err=",
		"open "+s.home+"/old [write] allow bytes=9 sha="+hexSum(data)+" err=",
	)
}

// TestProxySHA256FailedWrite: a WRITE the target refuses breaks the
// transfer (Ruling G12).
func TestProxySHA256FailedWrite(t *testing.T) {
	var writes atomic.Int32
	target, _ := startFake(t, 3, func(p packet, r request) []packet {
		if p.typ == typeWrite && writes.Add(1) == 1 {
			return []packet{statusPacket(p.id, fxFailure, "Failure")}
		}
		return fakeFS(p, r)
	})
	g := &fakeGuard{}
	s := run(t, g, target, "/home/u")
	s.open(t)
	h, err := s.c.Open("f", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
	require.NoError(t, err)
	require.Equal(t, &sftptest.StatusError{Code: 4, Msg: "Failure"}, s.c.WriteAt(h, 0, []byte("aaa")))
	require.NoError(t, s.c.WriteAt(h, 3, []byte("bbb")))
	require.NoError(t, s.c.Close(h))
	sameLog(t, g, "open /home/u/f [write] allow bytes=3 sha= err=")
}

// TestProxySHA256BrokenByOtherWrites: a write handle has no sha256 when an
// allowed op may change its file besides its own WRITEs (Ruling T5-c);
// fsync and a read (stat) of the path do not.
func TestProxySHA256BrokenByOtherWrites(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	write(t, filepath.Join(s.home, "src"), []byte("source"))
	data := []byte("data")
	cases := map[string]func(h string){
		"copy-data": func(h string) {
			src, err := s.c.Open("src", sftptest.FlagRead)
			require.NoError(t, err)
			require.NoError(t, s.c.Extended("copy-data", src, uint64(0), uint64(0), h, uint64(4)))
			require.NoError(t, s.c.Close(src))
		},
		"fsetstat": func(h string) { require.NoError(t, s.c.Chmod(h, 0o600)) },
		"setstat":  func(string) { raw(t, s, cat([]byte{typeSetstat}, u32(1), str("setstat"), u32(0))) },
		"lsetstat": func(string) { require.NoError(t, s.c.Extended("lsetstat@openssh.com", "lsetstat", noAttrs)) },
		"rename":   func(string) { require.NoError(t, s.c.Rename("rename", "renamed")) },
		"posix-rename": func(string) {
			require.NoError(t, s.c.Extended("posix-rename@openssh.com", "posix-rename", "posix-renamed"))
		},
		"remove":   func(string) { require.NoError(t, s.c.Remove("remove")) },
		"hardlink": func(string) { require.NoError(t, s.c.Hardlink("hardlink", "hardlink2")) },
		"open": func(string) {
			h2, err := s.c.Open("open", sftptest.FlagWrite|sftptest.FlagTrunc) // both handles broken
			require.NoError(t, err)
			require.NoError(t, s.c.WriteAt(h2, 0, data))
			require.NoError(t, s.c.Close(h2))
		},
		"fsync": func(h string) { require.NoError(t, s.c.Extended("fsync@openssh.com", h)) },
		"stat":  func(string) { require.NoError(t, s.c.Stat("stat")) },
	}
	for name, change := range cases {
		h, err := s.c.Open(name, sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
		require.NoError(t, err)
		require.NoError(t, s.c.WriteAt(h, 0, data))
		change(h)
		require.NoError(t, s.c.Close(h))
	}
	n := 0
	for _, l := range g.logged() {
		if !strings.HasPrefix(l, "open ") || !strings.Contains(l, " [write] allow bytes=") {
			continue
		}
		n++
		broken := strings.Contains(l, " sha= ")
		keep := strings.HasPrefix(l, "open "+s.home+"/fsync ") || strings.HasPrefix(l, "open "+s.home+"/stat ")
		if broken == keep {
			t.Errorf("line %q: sha256 kept %v, want %v", l, !broken, keep)
		}
	}
	if n != len(cases)+1 { // the second write open of case "open"
		t.Fatalf("%d write open lines, want %d", n, len(cases)+1)
	}
}

// noAttrs is an empty attribute block.
const noAttrs = uint32(0)

// raw sends a request through the client and wants STATUS OK.
func raw(t *testing.T, s *session, p []byte) {
	t.Helper()
	if code := rawStatus(t, s, p); code != fxOK {
		t.Fatalf("status %d, want OK", code)
	}
}
