package tunnel

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

type authCall struct {
	gatewayID, instanceID uuid.UUID
	serial                string
}

type hbCall struct {
	instanceID          uuid.UUID
	version             string
	connectors, modules []string
}

type endCall struct {
	orgID, instanceID, id uuid.UUID
	active                []uuid.UUID
	reason                string
	c                     *Counters
}

// fake implements every dependency interface and records the calls.
type fake struct {
	mu        sync.Mutex
	instances map[uuid.UUID]Gateway // instance id -> identity
	authErr   map[uuid.UUID]error   // instance id -> forced Authenticate error
	auths     []authCall
	hbs       []hbCall
	hbErr     error

	renewed  []uuid.UUID
	renewCSR []byte

	users      map[string]User // "fp:<fp>" / "login:<login>"
	userOrgs   []uuid.UUID
	owned      bool
	ownedType  string   // the resource type OwnedBy reports
	revealed   []string // the resource type of every Reveal
	ownedCalls [][3]uuid.UUID
	pinned     []gossh.PublicKey
	pinErr     error

	secret     Secret
	revealErr  error
	reveals    int
	starts     []SessionStart
	accessLeft time.Duration               // what Start tells of the support access; 0: a regular member
	support    map[[4]uuid.UUID]*uuid.UUID // org, instance, resource, session -> its request, nil: a member's
	pinSupport []*uuid.UUID                // the mark of each pinned key
	sessionID  uuid.UUID
	ends       []endCall
	endErr     error
	settled    []endCall
	asked      []uuid.UUID // what Settle returns

	orgBuilds map[uuid.UUID]int    // org -> Org calls
	builds    map[[2]uuid.UUID]int // (org, pool) -> Pool calls
	buildFail int                  // fail the next N builds
	orgFail   int                  // fail the next N Org calls
	failPool  uuid.UUID            // fail the next build of this pool
	snapshot  func(orgID, gatewayID uuid.UUID) *gatewayv1.Snapshot

	buildDelay  atomic.Int64                  // nanoseconds every Pool call sleeps outside the lock
	inflight    atomic.Int32                  // Pool calls running now
	maxInflight atomic.Int32                  // highest inflight seen
	hold        atomic.Pointer[chan struct{}] // set: Pool returns once it is closed or ctx ends
	authDelay   atomic.Int64                  // nanoseconds every Authenticate sleeps outside the lock

	ingest    fakeIngest
	beat      beatRecord
	approvals fakeApprovals
}

// recCall is one IngestChunk (seq, hash, gz) or FinishRecording (chunks, bytes, hash) call.
type recCall struct {
	orgID, instanceID, sessionID uuid.UUID
	n                            int
	bytes                        int64
	hash, gz                     []byte
}

// fakeIngest implements RecordingIngest and returns err from every call.
type fakeIngest struct {
	mu       sync.Mutex
	err      error
	chunks   []recCall
	finishes []recCall
}

func (r *fakeIngest) IngestChunk(_ context.Context, orgID, instanceID, sessionID uuid.UUID, seq int, hash, gz []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chunks = append(r.chunks, recCall{orgID: orgID, instanceID: instanceID, sessionID: sessionID, n: seq, hash: hash, gz: gz})
	return r.err
}

func (r *fakeIngest) FinishRecording(_ context.Context, orgID, instanceID, sessionID uuid.UUID, chunks int, bytes int64, finalHash []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finishes = append(r.finishes, recCall{orgID: orgID, instanceID: instanceID, sessionID: sessionID, n: chunks, bytes: bytes, hash: finalHash})
	return r.err
}

// with runs fn under the fake's lock to read or change its state.
func (r *fakeIngest) with(fn func(r *fakeIngest)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(r)
}

func newFake() *fake {
	return &fake{instances: map[uuid.UUID]Gateway{}, authErr: map[uuid.UUID]error{}, users: map[string]User{},
		orgBuilds: map[uuid.UUID]int{}, builds: map[[2]uuid.UUID]int{}, sessionID: uuid.New()}
}

func (f *fake) Authenticate(_ context.Context, gatewayID, instanceID uuid.UUID, serial string) (Gateway, error) {
	time.Sleep(time.Duration(f.authDelay.Load()))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auths = append(f.auths, authCall{gatewayID, instanceID, serial})
	if err := f.authErr[instanceID]; err != nil {
		return Gateway{}, err
	}
	g, ok := f.instances[instanceID]
	if !ok || g.ID != gatewayID {
		return Gateway{}, apperr.ErrUnauthenticated
	}
	g.CertSerial = serial // every accepted serial is the current one
	return g, nil
}

func (f *fake) Heartbeat(_ context.Context, instanceID uuid.UUID, version string, connectors, modules []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hbs = append(f.hbs, hbCall{instanceID, version, connectors, modules})
	return f.hbErr
}

func (f *fake) Renew(_ context.Context, instanceID uuid.UUID, csrDER []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewed = append(f.renewed, instanceID)
	f.renewCSR = csrDER
	return []byte("CERT"), nil
}

func (f *fake) lookup(orgID uuid.UUID, key string) (User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userOrgs = append(f.userOrgs, orgID)
	u, ok := f.users[key]
	if !ok {
		return User{}, apperr.ErrNotFound
	}
	return u, nil
}

func (f *fake) ByFingerprint(_ context.Context, orgID uuid.UUID, fp string) (User, error) {
	return f.lookup(orgID, "fp:"+fp)
}

func (f *fake) ByLogin(_ context.Context, orgID uuid.UUID, login string) (User, error) {
	return f.lookup(orgID, "login:"+login)
}

func (f *fake) OwnedBy(_ context.Context, orgID, gatewayID, resourceID uuid.UUID) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ownedCalls = append(f.ownedCalls, [3]uuid.UUID{orgID, gatewayID, resourceID})
	if !f.owned {
		return "", false, nil
	}
	return f.ownedType, true, nil
}

func (f *fake) Reveal(_ context.Context, _ SessionStart, resourceType string) (Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reveals++
	f.revealed = append(f.revealed, resourceType)
	return f.secret, f.revealErr
}

func (*fake) AsksOutside(resourceType string) bool { return resourceType == "mcp" }

func (f *fake) Start(_ context.Context, s SessionStart) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.AccessLeft != nil && f.accessLeft > 0 {
		*s.AccessLeft = f.accessLeft
	}
	s.AccessLeft = nil // where the answer goes, not what is asked for
	f.starts = append(f.starts, s)
	return f.sessionID, nil
}

func (f *fake) End(_ context.Context, orgID, instanceID, id uuid.UUID, reason string, c *Counters, _ *SessionResult) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ends = append(f.ends, endCall{orgID: orgID, instanceID: instanceID, id: id, reason: reason, c: c})
	return f.endErr
}

func (f *fake) Settle(_ context.Context, orgID, instanceID uuid.UUID, active []uuid.UUID) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settled = append(f.settled, endCall{orgID: orgID, instanceID: instanceID, active: active})
	return f.asked, nil
}

func (f *fake) Org(_ context.Context, orgID uuid.UUID) (*gatewayv1.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.orgBuilds[orgID]++
	if f.orgFail > 0 {
		f.orgFail--
		return nil, apperr.ErrUnavailable
	}
	return &gatewayv1.Snapshot{CedarPolicies: "permit(principal, action, resource);", Members: []*gatewayv1.Member{{UserId: orgID.String()}}}, nil
}

func (f *fake) Pool(ctx context.Context, org *gatewayv1.Snapshot, orgID, gatewayID uuid.UUID) (*gatewayv1.Snapshot, error) {
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for m := f.maxInflight.Load(); n > m; m = f.maxInflight.Load() {
		if f.maxInflight.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(time.Duration(f.buildDelay.Load()))
	snap, err := f.pool(org, orgID, gatewayID)
	if hold := f.hold.Load(); hold != nil {
		select {
		case <-*hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return snap, err
}

// pool counts the build and reads its result: f.snapshot, else org with
// the pool id as the blocklist.
func (f *fake) pool(org *gatewayv1.Snapshot, orgID, gatewayID uuid.UUID) (*gatewayv1.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.builds[[2]uuid.UUID{orgID, gatewayID}]++
	if f.failPool == gatewayID {
		f.failPool = uuid.Nil
		return nil, apperr.ErrUnavailable
	}
	if f.buildFail > 0 {
		f.buildFail--
		return nil, apperr.ErrUnavailable
	}
	if f.snapshot != nil {
		return f.snapshot(orgID, gatewayID), nil
	}
	out := proto.CloneOf(org)
	out.Blocklist = []string{gatewayID.String()}
	return out, nil
}

func (f *fake) buildCount(orgID, gatewayID uuid.UUID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.builds[[2]uuid.UUID{orgID, gatewayID}]
}

func (f *fake) orgBuildCount(orgID uuid.UUID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orgBuilds[orgID]
}

// with runs fn under the fake's lock to read or change its state.
func (f *fake) with(fn func(f *fake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fake) deps() Deps {
	return Deps{Gateways: f, Users: f, Resources: f, Credentials: f, Snapshots: f, Sessions: f, Recordings: &f.ingest, Health: f, Pools: f, Approvals: &f.approvals,
		Country: func(netip.Addr) string { return "NL" }}
}
