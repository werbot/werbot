package gateway

import (
	"context"
	"net/netip"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

func init() { sdksecrets.Register(countProvider{}) }

// countFakes holds the calls of each gwcount store by id.
var countFakes sync.Map // uuid.UUID -> *countFake

// countFake counts the Fetch and FetchBatch calls of one gwcount store; a
// ref whose path is "gone" is not found.
type countFake struct {
	mu              sync.Mutex
	fetches         int
	batches         [][]string // the paths of each FetchBatch
	batchRefusesAll bool
}

func (f *countFake) calls() (fetches int, batches [][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches, f.batches
}

// countProvider is the "gwcount" kind: it answers "<path>-pw".
type countProvider struct{}

func (countProvider) Kind() string                                       { return "gwcount" }
func (countProvider) Scheme() string                                     { return "gwcount" }
func (countProvider) Feature() sdk.Feature                               { return "" }
func (countProvider) ValidateRef(sdksecrets.Store, sdksecrets.Ref) error { return nil }

func (countProvider) AuthMethods() map[string]sdksecrets.Material {
	return map[string]sdksecrets.Material{"cert": sdksecrets.MaterialCert}
}

func (countProvider) ValidateStore(st sdksecrets.Store) (sdksecrets.Store, error) { return st, nil }

func countOf(id uuid.UUID) *countFake {
	f, _ := countFakes.Load(id)
	return f.(*countFake)
}

func (countProvider) Fetch(_ context.Context, st sdksecrets.Store, r sdksecrets.Ref, _ sdksecrets.Auth) ([]byte, error) {
	f := countOf(st.ID)
	f.mu.Lock()
	f.fetches++
	f.mu.Unlock()
	return countValue(r)
}

func (countProvider) FetchBatch(_ context.Context, st sdksecrets.Store, refs []sdksecrets.Ref, _ sdksecrets.Auth) []sdksecrets.Result {
	f := countOf(st.ID)
	f.mu.Lock()
	paths := make([]string, len(refs))
	for i, r := range refs {
		paths[i] = r.Path
	}
	f.batches = append(f.batches, paths)
	refuse := f.batchRefusesAll
	f.mu.Unlock()
	out := make([]sdksecrets.Result, len(refs))
	for i, r := range refs {
		if refuse {
			out[i].Err = sdksecrets.ErrUnavailable
			continue
		}
		out[i].Value, out[i].Err = countValue(r)
	}
	return out
}

func countValue(r sdksecrets.Ref) ([]byte, error) {
	if r.Path == "gone" {
		return nil, sdksecrets.ErrNotFound
	}
	return []byte(r.Path + "-pw"), nil
}

// slotRefControl starts sessions with primary as the credential and admin as
// the admin slot, both references.
type slotRefControl struct {
	*fakeControl
	primary, admin Secret
}

func (c slotRefControl) StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes,
	paths []string, args startArgs) (started, error) {
	st, err := c.fakeControl.StartSession(ctx, userID, resourceID, ip, kind, target, command, classes, paths, args)
	st.Secret, st.Admin = c.primary, &c.admin
	return st, err
}

// refEnv issues with the primary and admin references primary and admin
// into one gwcount store "main".
func refEnv(t *testing.T, primary, admin string, issuers ...*testIssuer) (*pipeEnv, *countFake) {
	t.Helper()
	e := issuing(t, issuers...)
	e.p.ctl = slotRefControl{fakeControl: e.f, primary: Secret{Kind: "password", ref: primary}, admin: Secret{Kind: "password", ref: admin, Username: "wb_admin"}}
	id := uuid.New()
	f := &countFake{}
	countFakes.Store(id, f)
	t.Cleanup(func() { countFakes.Delete(id) })
	e.p.resolver.Update([]*gatewayv1.SecretStore{{Id: id.String(), Name: "main", Kind: "gwcount", AuthMethod: "cert"}})
	return e, f
}

// TestOpenBatchesPrimaryAndAdmin: when an issuer applies, the primary and
// the admin references of one store are read in one FetchBatch and no
// Fetch; the issuer gets both values and both reads are audited. Without
// an applying issuer the admin slot is never read.
func TestOpenBatchesPrimaryAndAdmin(t *testing.T) {
	off := dynIssuer("dynamic_db_users", "fake")
	off.skip = true
	e, f := refEnv(t, "gwcount://main/primary", "gwcount://main/admin", off)
	s := e.open(t, "fake", KindTerminal)
	fetches, batches := f.calls()
	require.Equal(t, 1, fetches, "control: no issuer applies, only the primary is read")
	require.Empty(t, batches)
	require.Equal(t, "primary-pw", string(s.Secret.Value))
	e.p.abort(s)

	a := dynIssuer("dynamic_db_users", "fake")
	e, f = refEnv(t, "gwcount://main/primary", "gwcount://main/admin", a)
	s = e.open(t, "fake", KindTerminal)
	fetches, batches = f.calls()
	require.Zero(t, fetches, "no single Fetch")
	require.Equal(t, [][]string{{"primary", "admin"}}, batches, "one FetchBatch with both references")
	require.Len(t, a.sessions, 1)
	require.Equal(t, sdkgw.Secret{Kind: "password", Value: []byte("primary-pw")}, a.sessions[0].Secret, "the issuer gets the primary")
	require.Equal(t, []sdkgw.Secret{{Kind: "password", Value: []byte("admin-pw"), Username: "wb_admin"}}, a.admins)
	require.Len(t, s.fetches.list, 2, "both reads are audited")
	require.Equal(t, issuedMarker, string(s.Secret.Value))
	e.p.abort(s)
}

// TestOpenBatchFailures: a batch keeps the errors of single reads. A
// primary that fails refuses the session as a failed reference (no
// issuer runs); an admin slot that fails refuses it with ErrIssue at
// issue; a store refusing the whole batch refuses it as unavailable.
func TestOpenBatchFailures(t *testing.T) {
	a := dynIssuer("dynamic_db_users", "fake")
	e, _ := refEnv(t, "gwcount://main/gone", "gwcount://main/admin", a)
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, sdksecrets.ErrNotFound)
	require.NotErrorIs(t, err, ErrIssue)
	issues, _ := a.calls()
	require.Zero(t, issues, "no Issue without the primary")

	b := dynIssuer("dynamic_db_users", "fake")
	e, f := refEnv(t, "gwcount://main/primary", "gwcount://main/gone", b)
	_, err = e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrIssue)
	require.ErrorContains(t, err, "admin credential")
	issues, _ = b.calls()
	require.Zero(t, issues, "no Issue without the admin credential")
	fetches, batches := f.calls()
	require.Zero(t, fetches, "the failed admin read is not repeated")
	require.Len(t, batches, 1)

	c := dynIssuer("dynamic_db_users", "fake")
	e, f = refEnv(t, "gwcount://main/primary", "gwcount://main/admin", c)
	f.batchRefusesAll = true
	_, err = e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, sdksecrets.ErrUnavailable, "fail-closed")
	issues, _ = c.calls()
	require.Zero(t, issues)
}

// TestOpenGatedSessionReadsAdminAfterGate: a session a gate decides reads
// its admin slot only once the gate admitted it (Ruling T34-b): a refused
// session never reads it, an admitted one hands the issuer its value.
func TestOpenGatedSessionReadsAdminAfterGate(t *testing.T) {
	start := &testGate{on: "fake", admit: startFollow}
	a := dynIssuer("dynamic_db_users", "fake")
	e, f := refEnv(t, "gwcount://main/primary", "gwcount://main/admin", a)
	e.p.cfg.Runtime.AddGate(start.gate())
	s := e.open(t, "fake", KindTerminal)
	require.Equal(t, []sdkgw.Secret{{Kind: "password", Value: []byte("admin-pw"), Username: "wb_admin"}}, a.admins,
		"control: the admitted session's issuer gets the admin value")
	fetches, batches := f.calls()
	require.Equal(t, 2, fetches, "the primary at Open, the admin slot after the gate")
	require.Empty(t, batches)
	e.p.abort(s)

	refuse := &testGate{on: "fake", admit: refuseGate}
	b := dynIssuer("dynamic_db_users", "fake")
	e, f = refEnv(t, "gwcount://main/primary", "gwcount://main/admin", b)
	e.p.cfg.Runtime.AddGate(refuse.gate())
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrGateDenied)
	fetches, batches = f.calls()
	require.Equal(t, 1, fetches, "only the primary")
	require.Empty(t, batches, "the admin slot is never read")
	issues, _ := b.calls()
	require.Zero(t, issues)
}
