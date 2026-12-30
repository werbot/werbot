package tunnel

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// open_stream of a relay ticket carries the kind and the client's address, of
// any other ticket only the ticket. The ticket is read as the organization
// and instance of the certificate within streamOpenTimeout.
func TestHubOpenStreamCarriesKindAndIP(t *testing.T) {
	b, rt := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	msgs, errc := rawConn(t, g)
	firstSnapshot(t, msgs)

	ip, relay := netip.MustParseAddr("203.0.113.7"), gatewayv1.OpenStreamKind_OPEN_STREAM_KIND_RELAY
	for name, c := range map[string]struct {
		mode string
		ip   netip.Addr
		want *gatewayv1.OpenStream
	}{
		"relay":                    {"relay", ip, &gatewayv1.OpenStream{Kind: relay, ClientIp: "203.0.113.7"}},
		"relay without an address": {"relay", netip.Addr{}, &gatewayv1.OpenStream{Kind: relay}},
		"web":                      {"web", ip, &gatewayv1.OpenStream{}},
		"observe":                  {"observe", ip, &gatewayv1.OpenStream{}},
		"moderate":                 {"moderate", ip, &gatewayv1.OpenStream{}},
		"exec":                     {"exec", ip, &gatewayv1.OpenStream{}},
		"stream":                   {"stream", ip, &gatewayv1.OpenStream{}},
	} {
		ticket := uuid.New()
		c.want.TicketId = ticket.String()
		rt.set(func(r *realtimeFake) {
			r.openInfo = func(ctx context.Context, orgID, instanceID, ticketID uuid.UUID) (string, netip.Addr, error) {
				if got, want := [3]uuid.UUID{orgID, instanceID, ticketID}, [3]uuid.UUID{b.org, g.InstanceID, ticket}; got != want {
					t.Errorf("StreamOpenInfo(%v), want the certificate's organization and instance and the ticket %v", got, want)
				}
				if d, ok := ctx.Deadline(); !ok || time.Until(d) > streamOpenTimeout {
					t.Errorf("StreamOpenInfo deadline %v, %v; want within %v", d, ok, streamOpenTimeout)
				}
				return c.mode, c.ip, nil
			}
		})
		b.hub.StreamOpen(g.InstanceID.String() + ":" + ticket.String())
		if m := nextControl(t, msgs, errc, time.Second); !proto.Equal(m.GetOpenStream(), c.want) {
			t.Fatalf("%s: got %v, want %v", name, m, c.want)
		}
	}
}

// A ticket that cannot be read is dropped with a warning that names the
// instance and not the ticket; the stream goes on with the next message.
func TestHubOpenStreamReadFailure(t *testing.T) {
	var logs syncBuffer
	b, rt := newRealtimeBench(t, &logs)
	g := b.instance(t, b.org, uuid.New())
	msgs, errc := rawConn(t, g)
	firstSnapshot(t, msgs)
	rt.set(func(r *realtimeFake) {
		r.openInfo = func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (string, netip.Addr, error) {
			return "", netip.Addr{}, errors.New("database down")
		}
	})

	ticket, session := uuid.New(), uuid.New()
	b.hub.StreamOpen(g.InstanceID.String() + ":" + ticket.String())
	b.hub.SessionTerminate(g.InstanceID.String() + ":" + session.String())
	if m := nextControl(t, msgs, errc, time.Second); m.GetTerminate().GetSessionId() != session.String() {
		t.Fatalf("got %v, want the terminate after the failed read", m)
	}
	wantDropLogged(t, &logs, g, ticket)
	if extra := nextControl(t, msgs, errc, 200*time.Millisecond); extra != nil {
		t.Fatalf("got %v for a ticket that was not read", extra)
	}
}
