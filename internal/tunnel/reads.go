package tunnel

import (
	"context"
	"net/netip"
	"sync"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// maxSignIns is how many keys a replica remembers.
const maxSignIns = 100_000

// reads lets only a part of the pool go to what AuthenticateUser and StartSession read before
// a session starts, and to the logins and checks of application sessions (dbx.ReadPlaces), so
// that the starts themselves, and whoever ends an access, find a connection beside any number
// of those calls. Whoever is counted is a person of the calling gateway's organization: what a
// gateway says about others counts for its own.
type reads struct {
	places *dbx.Places

	mu      sync.Mutex
	signIns map[uuid.UUID]uuid.UUID // a key that belonged to a member at its last use, to that person
}

func newReads(places *dbx.Places) *reads {
	return &reads{places: places, signIns: map[uuid.UUID]uuid.UUID{}}
}

// person is who the reads of user in org count for.
func person(org, user uuid.UUID) uuid.UUID { return uuid.NewSHA1(org, []byte("user:"+user.String())) }

// appLogins is who the login codes and access tokens of org count for that open an application
// session, all as one person: whose they are nobody knows before they are read.
func appLogins(org uuid.UUID) uuid.UUID { return uuid.NewSHA1(org, []byte("app logins")) }

// appSession is who the checks of the application session with the token hash in org count
// for. Each session counts for itself, so the open applications of an organization do not wait
// for each other; the gateway counts the wrong tokens of each address.
func appSession(org uuid.UUID, hash [32]byte) uuid.UUID { return uuid.NewSHA1(org, hash[:]) }

// signIn is who the reads of m count for: the person of a certificate, which the gateway has
// verified, and of a key that this replica knows. All other keys of org count as one person,
// as anybody can offer any number of them, and so do its web tickets. key is what remember
// takes, uuid.Nil without one.
func (r *reads) signIn(org uuid.UUID, m *gatewayv1.AuthenticateUserRequest) (who, key uuid.UUID) {
	switch by := m.GetBy().(type) {
	case *gatewayv1.AuthenticateUserRequest_Cert:
		id, _ := uuid.Parse(by.Cert.GetUserId()) // byCert refuses an invalid one
		return person(org, id), uuid.Nil
	case *gatewayv1.AuthenticateUserRequest_WebTicket:
		return uuid.NewSHA1(org, []byte("web tickets")), uuid.Nil
	case *gatewayv1.AuthenticateUserRequest_FingerprintSha256:
		key = uuid.NewSHA1(org, []byte("key:"+by.FingerprintSha256))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if who, ok := r.signIns[key]; ok {
		return who, key
	}
	return uuid.NewSHA1(org, []byte("unknown")), key
}

// remember keeps that key belongs to user in org. When there are too many, any one goes.
func (r *reads) remember(org, key, user uuid.UUID) {
	if key == uuid.Nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signIns[key] = person(org, user)
	for k := range r.signIns {
		if len(r.signIns) <= maxSignIns {
			break
		}
		delete(r.signIns, k)
	}
}

// reading runs fn in a place of who and of org. The calls of who take turns by lane: the
// gateway asks about a key before its client has proved to have it, so whoever offers the key
// of somebody else from one address holds up the sign-ins from that address (source), not
// those from others and not the starts. Two ways to hold them up remain: many addresses, and
// the address of the victim, for example behind a balancer that hides the clients. Nothing in
// fn waits for a system outside, another place or, but for readingApp, a lock. Without a place
// in time the answer is Unavailable: the gateway tells its user to try again and reports no
// denial.
func (h *Handler) reading(ctx context.Context, org, who uuid.UUID, lane string, fn func() error) error {
	ran := false
	err := h.reads.places.Do(ctx, []uuid.UUID{uuid.NewSHA1(who, []byte(lane)), who, org}, func() error { ran = true; return fn() })
	if err != nil && !ran {
		return apperr.ToConnect(err)
	}
	return err
}

// appLockWait is how long a login or a check of an application session waits for each lock:
// whoever ends the access of its person has their membership and those sessions meanwhile. It
// is what a sign-in waits for the locks of the organization (orgstate.SignIn).
const appLockWait = 500 * time.Millisecond

// readingApp is reading for fn of an application session, whose client is at ip. Its locks
// (appLockWait) are the only ones that something in a place waits for.
func (h *Handler) readingApp(ctx context.Context, org, who uuid.UUID, ip netip.Addr, fn func(ctx context.Context) error) error {
	return h.reading(ctx, org, who, source(ip), func() error { return dbx.WithLockWait(ctx, appLockWait, fn) })
}

// startCredentials is what a session gets with its start.
type startCredentials struct {
	secret   Secret
	admin    *gatewayv1.Credential // nil: none
	required []string              // the modules it requires
}

// startCredentials reads what s needs, in a place of its person (reads). What asks a system
// outside comes after the place is free again: it may not answer.
func (h *Handler) startCredentials(ctx context.Context, g Gateway, s SessionStart) (c startCredentials, err error) {
	var typ string
	reveal := func() (err error) {
		if c.secret, err = h.d.Credentials.Reveal(ctx, s, typ); err != nil {
			return h.fail(ctx, "reveal credential", err)
		}
		return nil
	}
	err = h.reading(ctx, g.OrgID, person(g.OrgID, s.UserID), "start", func() (err error) {
		if typ, err = h.ownResource(ctx, g, s.ResourceID); err != nil {
			return err
		}
		route, err := h.route(ctx, g, s)
		if err != nil {
			return err
		}
		c.required = route.required
		if !h.d.Credentials.AsksOutside(typ) {
			if err := reveal(); err != nil {
				return err
			}
		}
		c.admin, err = h.adminCredential(ctx, g, s.ResourceID, route)
		return err
	})
	if err == nil && h.d.Credentials.AsksOutside(typ) {
		err = reveal()
	}
	return c, err
}

// source is the lane of the sign-ins from ip. One client may have all addresses of an IPv6
// network of 64 bits.
func source(ip netip.Addr) string {
	if ip.Is6() {
		p, _ := ip.Prefix(64)
		return p.String()
	}
	return ip.String()
}
