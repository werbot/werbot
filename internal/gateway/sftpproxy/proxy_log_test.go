package sftpproxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
)

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func sameLog(t *testing.T, g *fakeGuard, want ...string) {
	t.Helper()
	if got := g.logged(); !reflect.DeepEqual(got, want) {
		t.Fatalf("log:\n%q\nwant\n%q", got, want)
	}
}

// TestProxyLogsUnclosedHandles: a handle still open when the session ends
// is logged with "handle not closed" and no sha256.
func TestProxyLogsUnclosedHandles(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	h, err := s.c.Open("u", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
	require.NoError(t, err)
	require.NoError(t, s.c.WriteAt(h, 0, make([]byte, 100)))
	require.NoError(t, s.end(t))
	sameLog(t, g, "open "+s.home+"/u [write] allow bytes=100 sha= err=handle not closed")
}

// TestProxyOwnRequestsHidden: the client gets exactly one reply per
// request, under its own id, whatever ids it uses; the gateway's own
// REALPATH and LSTAT replies never reach it.
func TestProxyOwnRequestsHidden(t *testing.T) {
	g := &fakeGuard{}
	s := startProxy(t, g, newHome(t))
	write(t, filepath.Join(s.home, "x"), nil)
	require.NoError(t, os.Symlink(filepath.Join(s.home, "nodir", "y"), filepath.Join(s.home, "dl")))
	for _, id := range []uint32{0, 1, 0xFFFFFFFF, 1} {
		for _, p := range []string{"x", "nodir/y", "dl"} { // one, two and three own requests
			typ, body, err := s.c.Raw(cat([]byte{typeStat}, u32(id), str(p)))
			require.NoError(t, err)
			if !bytes.Equal(body[:4], u32(id)) || typ != typeAttrs && typ != typeStatus {
				t.Fatalf("reply %d to id %d carries id %x", typ, id, body[:4])
			}
		}
	}
	require.NoError(t, s.cli.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
	var ne net.Error
	if _, err := s.cli.Read(make([]byte, 1)); !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("an extra packet reached the client: %v", err)
	}
}

// TestProxyUnexpectedReply: a target reply to an id nobody sent, or a
// second reply to an answered one, closes the session (pending never
// grows past the requests in flight).
func TestProxyUnexpectedReply(t *testing.T) {
	g := &fakeGuard{}
	target, _ := startFake(t, 3, func(p packet, r request) []packet {
		return append(fakeFS(p, r), statusPacket(999, fxOK, "Success"))
	})
	s := run(t, g, target, "/home/u")
	s.open(t)
	if err := s.wait(t); !errors.Is(err, ErrMalformed) {
		t.Fatalf("Proxy: %v, want ErrMalformed", err)
	}

	target, _ = startFake(t, 3, func(p packet, r request) []packet { // a second reply to an answered id
		a := fakeFS(p, r)
		if p.typ == typeStat {
			a = append(a, a...)
		}
		return a
	})
	s = run(t, g, target, "/home/u")
	s.open(t)
	_ = s.c.Stat("x")
	if err := s.wait(t); !errors.Is(err, ErrMalformed) {
		t.Fatalf("Proxy after a repeated reply: %v, want ErrMalformed", err)
	}
}

// TestProxyLimits: an oversized packet, more than MaxInFlight requests
// awaiting a reply and a malformed request close the session.
func TestProxyLimits(t *testing.T) {
	limit := func(frames ...[]byte) error {
		target, _ := startFake(t, 3, fakeFS)
		s := run(t, &fakeGuard{}, target, "/home/u")
		s.open(t)
		go func() {
			for _, f := range frames {
				if _, err := s.cli.Write(f); err != nil {
					return
				}
			}
		}()
		return s.wait(t)
	}
	if err := limit(u32(MaxPacket + 1)); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("oversized packet: %v", err)
	}
	var reads [][]byte
	for i := range MaxInFlight + 1 {
		reads = append(reads, frame(cat([]byte{typeRead}, u32(uint32(i)), str("h"), u64(0), u32(16))))
	}
	if err := limit(reads...); !errors.Is(err, ErrTooManyRequests) {
		t.Fatalf("%d requests in flight: %v", MaxInFlight+1, err)
	}
	if err := limit(frame(cat([]byte{typeOpen}, u32(1), u32(100), []byte("short")))); !errors.Is(err, ErrMalformed) {
		t.Fatalf("bad OPEN: %v", err)
	}
}

// TestProxyMaxHandles: past MaxHandles open handles an OPEN is refused
// without a decision and logged as deny; a CLOSE frees a slot.
func TestProxyMaxHandles(t *testing.T) {
	target, _ := startFake(t, 3, fakeFS)
	g := &fakeGuard{}
	s := run(t, g, target, "/home/u")
	s.open(t)
	var first string
	for i := range MaxHandles {
		h, err := s.c.Open("f", sftptest.FlagRead)
		require.NoError(t, err)
		if i == 0 {
			first = h
		}
	}
	_, err := s.c.Open("f", sftptest.FlagRead)
	require.Equal(t, &sftptest.StatusError{Code: 4, Msg: "too many open handles"}, err)
	if n := len(g.checked()); n != MaxHandles {
		t.Fatalf("%d decisions, want %d", n, MaxHandles)
	}
	if g.lines(refusedLine(`open "f"`, "[read]", "too many open handles")) != 1 {
		t.Fatal("no deny line for the open past MaxHandles")
	}
	require.NoError(t, s.c.Close(first))
	_, err = s.c.Open("f", sftptest.FlagRead)
	require.NoError(t, err)
}

// frame prefixes p with its length.
func frame(p []byte) []byte { return cat(u32(uint32(len(p))), p) } //nolint:gosec // test packets
