package sftpproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// TestProxyPassthrough: allowed transfers reach the target byte for byte;
// each open is logged at CLOSE with its bytes and the file's sha256.
func TestProxyPassthrough(t *testing.T) {
	s := startProxy(t, &fakeGuard{}, newHome(t))
	data := make([]byte, 100<<10)
	_, _ = rand.Read(data)
	require.NoError(t, s.c.Put("a.txt", data, 32<<10))
	if disk, _ := os.ReadFile(filepath.Join(s.home, "a.txt")); !bytes.Equal(disk, data) {
		t.Fatal("the target's file differs from the bytes sent")
	}
	got, err := s.c.Get("a.txt", 32<<10)
	require.NoError(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("Get returned other bytes")
	}
	if err := s.end(t); err != nil {
		t.Fatalf("Proxy after the client left: %v", err)
	}
	sum := sha256.Sum256(data)
	want := []string{
		"open " + s.home + "/a.txt [write] allow bytes=102400 sha=" + hex.EncodeToString(sum[:]) + " err=",
		"open " + s.home + "/a.txt [read] allow bytes=102400 sha=" + hex.EncodeToString(sum[:]) + " err=",
	}
	if got := s.g.logged(); !reflect.DeepEqual(got, want) {
		t.Fatalf("log:\n%q\nwant\n%q", got, want)
	}
}

// TestProxyHomeDetection: every op carries the target's home; a home with a
// glob byte closes the session.
func TestProxyHomeDetection(t *testing.T) {
	s := startProxy(t, &fakeGuard{}, newHome(t))
	write(t, filepath.Join(s.home, "x"), nil)
	require.NoError(t, s.c.Stat("x"))
	if ops := s.g.checked(); len(ops) != 1 || ops[0].Home != s.home {
		t.Fatalf("ops %+v, want Home %q", ops, s.home)
	}

	home := filepath.Join(newHome(t), "a*b")
	require.NoError(t, os.Mkdir(home, 0o750))
	s = startProxy(t, &fakeGuard{}, home)
	if err := s.wait(t); err == nil || err.Error() != "sftp: unsupported home directory" {
		t.Fatalf("Proxy: %v, want sftp: unsupported home directory", err)
	}
}

// TestProxyHomeUnsafe: a home that cannot stand in for "~" (Ruling G7), or
// none, closes the session.
func TestProxyHomeUnsafe(t *testing.T) {
	homes := []string{"home/u", "~", "/home/../u", "/home/u/", "/home/u\x01", "/home/\xffu", "/home/u*", "/home/u?", "/home/[u", `/home/u\`}
	for _, home := range homes {
		target, _ := startFake(t, 3, func(p packet, r request) []packet {
			if p.typ == typeRealpath && r.paths[0] == "." {
				return []packet{namePacket(p.id, home)}
			}
			return fakeFS(p, r)
		})
		g := &fakeGuard{}
		s := run(t, g, target, "")
		s.open(t)
		if err := s.wait(t); err == nil || err.Error() != "sftp: unsupported home directory" {
			t.Errorf("home %q: %v, want sftp: unsupported home directory", home, err)
		}
	}
	target, _ := startFake(t, 3, func(p packet, _ request) []packet {
		return []packet{statusPacket(p.id, fxPermissionDenied, "Permission denied")}
	})
	s := run(t, &fakeGuard{}, target, "")
	s.open(t)
	if err := s.wait(t); err == nil || err.Error() != "sftp: cannot resolve home directory" {
		t.Fatalf("home refused: %v, want sftp: cannot resolve home directory", err)
	}
}

// TestProxyDeniedNotForwarded: a denied op is answered with
// SSH_FX_PERMISSION_DENIED and the verdict's message; the target never
// sees it.
func TestProxyDeniedNotForwarded(t *testing.T) {
	g := &fakeGuard{decide: denyIf(func(op Op) bool { return op.Name != "stat" }, "uploads only")}
	s := startProxy(t, g, newHome(t))
	write(t, filepath.Join(s.home, "keep.txt"), []byte("keep"))
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "uploads only"}, s.c.Put("b.txt", []byte("x"), 1))
	if _, err := os.Stat(filepath.Join(s.home, "b.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a denied open created the file")
	}
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "uploads only"}, s.c.Remove("keep.txt"))
	if data, _ := os.ReadFile(filepath.Join(s.home, "keep.txt")); string(data) != "keep" {
		t.Fatal("a denied remove reached the target")
	}
	require.NoError(t, s.c.Stat("keep.txt")) // the session goes on
}

// TestProxyLogsDenied: a denial is a decision deny line with the verdict's
// policies and message.
func TestProxyLogsDenied(t *testing.T) {
	g := &fakeGuard{decide: denyIf(func(Op) bool { return true }, "uploads only")}
	s := startProxy(t, g, newHome(t))
	require.Equal(t, &sftptest.StatusError{Code: 3, Msg: "uploads only"}, s.c.Put("b.txt", []byte("x"), 1))
	require.NoError(t, s.end(t))
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.entries) != 1 {
		t.Fatalf("entries %+v, want one", g.entries)
	}
	e := g.entries[0]
	want := dbproxy.Entry{T: e.T, Kind: "file", Text: "open " + s.home + "/b.txt", Classes: []string{"write"},
		Decision: "deny", PolicyIDs: []string{"deny-1"}, DurationUS: e.DurationUS, Error: "uploads only"}
	if !reflect.DeepEqual(e, want) {
		t.Fatalf("entry %+v, want %+v", e, want)
	}
}

// TestProxyVersion: a target speaking another version closes the session.
func TestProxyVersion(t *testing.T) {
	target, _ := startFake(t, 6, fakeFS)
	s := run(t, &fakeGuard{}, target, "")
	go func() { _, _ = sftptest.NewClient(s.cli) }()
	if err := s.wait(t); err == nil || err.Error() != "sftp: unsupported protocol version 6" {
		t.Fatalf("Proxy: %v, want sftp: unsupported protocol version 6", err)
	}
}

// TestProxyCancel: cancelling the context in the middle of a Get ends the
// proxy within a second, the sftp-server process with it, and leaves no
// goroutine behind.
func TestProxyCancel(t *testing.T) {
	bin := sshtest.SFTPServer(t)
	base := runtime.NumGoroutine()
	home := newHome(t)
	write(t, filepath.Join(home, "big"), make([]byte, 1<<20))
	srv := sftptest.StartServer(t, bin, home)
	s := run(t, &fakeGuard{}, srv, home)
	s.open(t)
	h, err := s.c.Open("big", sftptest.FlagRead)
	require.NoError(t, err)
	_, err = s.c.ReadAt(h, 0, 32<<10)
	require.NoError(t, err)
	t0 := time.Now()
	s.cancel()
	if err := s.wait(t); !errors.Is(err, context.Canceled) || time.Since(t0) > time.Second {
		t.Fatalf("Proxy: %v after %v, want context.Canceled within 1s", err, time.Since(t0))
	}
	if _, err := s.c.ReadAt(h, 32<<10, 32<<10); err == nil {
		t.Fatal("a read succeeded after the cancel")
	}
	select {
	case <-srv.Exited:
	case <-time.After(time.Second):
		t.Fatal("sftp-server still runs after the cancel")
	}
	_ = s.cli.Close()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines: %d, want ≤ %d", runtime.NumGoroutine(), base)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestProxyCancelDuringCheck: cancelling the context while the guard waits
// (an approval) ends the proxy; the op never reaches the target.
func TestProxyCancelDuringCheck(t *testing.T) {
	waiting := make(chan struct{})
	g := &fakeGuard{decide: func(ctx context.Context, _ Op) (dbproxy.Verdict, error) {
		close(waiting)
		<-ctx.Done()
		return dbproxy.Verdict{}, ctx.Err()
	}}
	s := startProxy(t, g, newHome(t))
	got := make(chan error, 1)
	go func() { got <- s.c.Put("f", []byte("x"), 1) }()
	<-waiting
	t0 := time.Now()
	s.cancel()
	if err := s.wait(t); !errors.Is(err, context.Canceled) || time.Since(t0) > time.Second {
		t.Fatalf("Proxy: %v after %v, want context.Canceled within 1s", err, time.Since(t0))
	}
	if err := <-got; err == nil {
		t.Fatal("the open succeeded after the cancel")
	}
	if _, err := os.Stat(filepath.Join(s.home, "f")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the waiting open reached the target")
	}
}
