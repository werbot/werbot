package tenancy

import (
	"maps"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// autos registers Auto for methods of the werbot.v1 service.
func autos(service string, methods ...string) {
	for _, m := range methods {
		Case("/werbot.v1."+service+"/"+m, Auto)
	}
}

// public marks methods of the werbot.v1 service public for reason.
func public(service, reason string, methods ...string) {
	for _, m := range methods {
		Public("/werbot.v1."+service+"/"+m, reason)
	}
}

// spec is the Auto check with a caller, requests or objects of its own:
// the attack sends B's ids (and B's template), the control A's, both as a
// user of A; B's data stays unchanged.
type spec struct {
	// as is A's client for one call; nil: a browser session of A's owner.
	as func(t testing.TB, e Env) *http.Client
	// tmpl is the protojson of the non-id fields of the request on the side
	// of tn (B: the attack, A: the control); nil: none.
	tmpl func(t testing.TB, e Env, tn werbottest.Tenant) string
	// seed adds objects to tn (isB: B) and returns their ids by id map key;
	// they win over the id map.
	seed func(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID
	// answer checks the body of an OK answer.
	answer func(t testing.TB, e Env, body string)
}

// run is the CaseFunc of s.
func (s spec) run(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	require.NoError(t, s.err(t, e, m))
}

// err adds the objects of s.seed, builds the attack (B's ids and template)
// and the control (A's) and runs them through check as A's caller; B's seed
// ids join the trace.
func (s spec) err(t testing.TB, e Env, m protoreflect.MethodDescriptor) error {
	t.Helper()
	e.AIDs, e.BIDs = maps.Clone(e.AIDs), maps.Clone(e.BIDs)
	if s.seed != nil {
		maps.Copy(e.AIDs, s.seed(t, e, e.A, false))
		maps.Copy(e.BIDs, s.seed(t, e, e.B, true))
	}
	p := probe{caller: e.A, user: e.A.Owner, attack: e.BIDs, control: e.AIDs}
	if s.as != nil {
		p.as = func(t testing.TB) *http.Client { return s.as(t, e) }
	}
	if s.answer != nil {
		p.answer = func(t testing.TB, body string) { s.answer(t, e, body) }
	}
	return check(t, e, m, p, request(t, m, s.template(t, e, e.B), p.attack), request(t, m, s.template(t, e, e.A), p.control))
}

func (s spec) template(t testing.TB, e Env, tn werbottest.Tenant) string {
	if s.tmpl == nil {
		return ""
	}
	return s.tmpl(t, e, tn)
}

// fixed is a template that is the same on both sides.
func fixed(json string) func(testing.TB, Env, werbottest.Tenant) string {
	return func(testing.TB, Env, werbottest.Tenant) string { return json }
}

// asMember is a browser session of A's member: the user whose objects
// (SSH keys, agents) the fixture holds.
func asMember(t testing.TB, e Env) *http.Client { return e.Srv.ClientAs(t, e.A, e.A.Member) }
