package tunnel

import (
	"net/netip"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// A person has one share for the reads of sign-ins and starts together. When it is taken, the
// next call of the person waits; others of the organization do not.
func TestReadsOfPerson(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		for _, key := range []string{annKey, bobKey} {
			require.NoError(t, r.signIn(t, r.a, key)) // the server knows them from here on
		}
		free := hold(&r.atRead, 2, func(i int) {
			if i == 0 {
				assert.NoError(t, r.signIn(t, r.a, annKey))
			} else {
				assert.NoError(t, r.session(t, r.a, r.ann))
			}
		})
		r.busy(t, "ann starts", func() error { return r.session(t, r.a, r.ann) })
		r.busy(t, "ann signs in", func() error { return r.signIn(t, r.a, annKey) })
		atOnce(t, "bob starts", func() error { return r.session(t, r.a, r.bob) })
		atOnce(t, "bob signs in", func() error { return r.signIn(t, r.a, bobKey) })
		free()
		atOnce(t, "ann starts", func() error { return r.session(t, r.a, r.ann) })
	})
}

// The agents of a person have no share of their own, however many runs there are.
func TestReadsOfAgents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		free := hold(&r.atRead, 2, func(int) { assert.NoError(t, r.sessionOf(t, r.a, r.ann, uuid.NewString())) })
		r.busy(t, "ann starts", func() error { return r.session(t, r.a, r.ann) })
		r.busy(t, "another agent of ann", func() error { return r.sessionOf(t, r.a, r.ann, uuid.NewString()) })
		atOnce(t, "an agent of bob", func() error { return r.sessionOf(t, r.a, r.bob, uuid.NewString()) })
		free()
	})
}

// An organization has half of all places, however many people its gateways name.
func TestReadsOfOrganization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		free := hold(&r.atRead, 40, func(int) { _ = r.session(t, r.b, uuid.New()) })
		r.busy(t, "somebody of B", func() error { return r.session(t, r.b, uuid.New()) })
		atOnce(t, "ann", func() error { return r.session(t, r.a, r.ann) })
		atOnce(t, "bob signs in", func() error { return r.signIn(t, r.a, bobKey) })
		free()
	})
}

// A gateway that names a person or a key of another organization takes nothing of theirs.
func TestReadsNamedFromOutside(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		require.NoError(t, r.signIn(t, r.a, annKey))
		free := hold(&r.atRead, 40, func(i int) {
			if i%2 == 0 {
				_ = r.session(t, r.b, r.ann)
			} else {
				_ = r.signIn(t, r.b, annKey)
			}
		})
		for range 10 {
			atOnce(t, "ann signs in", func() error { return r.signIn(t, r.a, annKey) })
			atOnce(t, "ann starts", func() error { return r.session(t, r.a, r.ann) })
		}
		free()
	})
}

// All keys that the server does not know count as one person of the organization, so any
// number of them leaves room for its members. A key is known after its first sign-in.
func TestReadsOfUnknownKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newReadsRig()
		require.NoError(t, r.signIn(t, r.a, annKey))
		free := hold(&r.atRead, 40, func(i int) { _ = r.signIn(t, r.a, "SHA256:"+strconv.Itoa(i)) })
		atOnce(t, "ann signs in", func() error { return r.signIn(t, r.a, annKey) })
		atOnce(t, "ann starts", func() error { return r.session(t, r.a, r.ann) })
		atOnce(t, "bob starts", func() error { return r.session(t, r.a, r.bob) })
		r.busy(t, "the first sign-in of bob", func() error { return r.signIn(t, r.a, bobKey) })
		free()
		atOnce(t, "bob signs in", func() error { return r.signIn(t, r.a, bobKey) })
		free = hold(&r.atRead, 40, func(i int) { _ = r.signIn(t, r.a, "SHA256:"+strconv.Itoa(i)) })
		atOnce(t, "bob signs in again", func() error { return r.signIn(t, r.a, bobKey) })
		free()
	})
}

// The gateway asks about a key before the client proves to have it. Whoever offers the public
// key of ann, or any number of unknown ones, from another address holds up neither her
// sign-in nor her start, nor the first sign-in of bob. The same address is held up.
func TestReadsOfferedKeys(t *testing.T) {
	for _, ip := range []string{"203.0.113.7", "2001:db8::7"} {
		for _, key := range []string{annKey, "SHA256:nobody"} {
			synctest.Test(t, func(t *testing.T) {
				r := newReadsRig()
				require.NoError(t, r.signIn(t, r.a, annKey))
				r.slow = 2 * time.Millisecond
				for range 6000 {
					go func() { _ = r.signInFrom(t, r.a, key, ip) }()
				}
				synctest.Wait()
				begin := time.Now()
				require.NoError(t, r.signIn(t, r.a, annKey), "%s offers %s", ip, key)
				require.NoError(t, r.session(t, r.a, r.ann))
				require.NoError(t, r.signIn(t, r.a, bobKey))
				assert.Less(t, time.Since(begin), 50*time.Millisecond)
				begin = time.Now()
				_ = r.signInFrom(t, r.a, key, ip)
				assert.Greater(t, time.Since(begin), time.Second, "the same address waits behind the offers")
				time.Sleep(time.Minute)
			})
		}
	}
}

// One client may have a whole /64 network of IPv6; IPv4 clients are apart.
func TestSource(t *testing.T) {
	of := func(ip string) string { return source(netip.MustParseAddr(ip)) }
	assert.Equal(t, of("2001:db8::7"), of("2001:db8::ffff:1"))
	assert.NotEqual(t, of("2001:db8::7"), of("2001:db8:0:1::7"))
	assert.NotEqual(t, of("10.0.0.1"), of("10.0.0.2"))
}

// Whom the reads of a sign-in count for: the person of a certificate or of a known key, in the
// calling organization; the unknown keys together, the web tickets together.
func TestReadsSignIn(t *testing.T) {
	r, a, b, ann, bob := newReads(nil), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	who := func(org uuid.UUID, m *gatewayv1.AuthenticateUserRequest) uuid.UUID {
		id, key := r.signIn(org, m)
		r.remember(org, key, ann)
		return id
	}
	key := func(k string) *gatewayv1.AuthenticateUserRequest {
		return &gatewayv1.AuthenticateUserRequest{By: &gatewayv1.AuthenticateUserRequest_FingerprintSha256{FingerprintSha256: k}}
	}
	ticket := func() *gatewayv1.AuthenticateUserRequest {
		return &gatewayv1.AuthenticateUserRequest{By: &gatewayv1.AuthenticateUserRequest_WebTicket{WebTicket: uuid.NewString()}}
	}
	cert := &gatewayv1.AuthenticateUserRequest{By: &gatewayv1.AuthenticateUserRequest_Cert{Cert: &gatewayv1.CertIdentity{UserId: ann.String()}}}

	unknown := who(a, key("k1"))
	assert.Equal(t, unknown, who(a, key("k2")))
	assert.Equal(t, person(a, ann), who(a, key("k1")))
	assert.Equal(t, person(a, ann), who(a, cert))
	assert.Equal(t, who(a, ticket()), who(a, ticket()))
	assert.Len(t, r.signIns, 2, "nothing is kept of tickets and certificates")
	seen := map[uuid.UUID]bool{unknown: true, person(a, ann): true, who(a, ticket()): true, who(b, key("k1")): true, who(b, cert): true, who(b, ticket()): true}
	assert.Len(t, seen, 6, "six different shares")

	_, k := r.signIn(a, key("k1"))
	r.remember(a, k, bob)
	id, _ := r.signIn(a, key("k1"))
	assert.Equal(t, person(a, bob), id, "the key has moved")
}
