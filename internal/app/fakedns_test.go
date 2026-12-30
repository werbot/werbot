package app

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

// names is a DNS server on loopback that the process asks instead of the
// system's. A name gives its addresses one by one and stays at the last.
type names struct {
	mu   sync.Mutex
	next map[string][]netip.Addr
	seen map[string]map[netip.Addr]int
}

func startNames(t *testing.T) *names {
	t.Helper()
	n := &names{next: map[string][]netip.Addr{}, seen: map[string]map[netip.Addr]int{}}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	go n.serve(pc)
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
	t.Cleanup(func() { net.DefaultResolver = old; _ = pc.Close() })
	return n
}

// set gives name its answers from now on.
func (n *names) set(name string, as ...netip.Addr) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.next[name], n.seen[name] = as, map[netip.Addr]int{}
}

// answered counts the answers a for name since set.
func (n *names) answered(name string, a netip.Addr) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.seen[name][a]
}

func (n *names) serve(pc net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		l, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		var m dnsmessage.Message
		if m.Unpack(buf[:l]) != nil || len(m.Questions) != 1 {
			continue
		}
		n.answer(&m)
		if b, err := m.Pack(); err == nil {
			_, _ = pc.WriteTo(b, from)
		}
	}
}

// answer fills the reply: an unknown name does not exist, a known one has no
// record but A.
func (n *names) answer(m *dnsmessage.Message) {
	q := m.Questions[0]
	m.Response, m.Authoritative, m.Additionals = true, true, nil
	n.mu.Lock()
	defer n.mu.Unlock()
	name := q.Name.String()
	as := n.next[name]
	if len(as) == 0 {
		m.RCode = dnsmessage.RCodeNameError
		return
	}
	if q.Type != dnsmessage.TypeA {
		return
	}
	n.seen[name][as[0]]++
	m.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class},
		Body: &dnsmessage.AResource{A: as[0].As4()}}}
	if len(as) > 1 {
		n.next[name] = as[1:]
	}
}
