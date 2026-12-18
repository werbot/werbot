// Package tenancy calls every RPC of werbot.v1 (and of werbot.ee.v1 when the
// EE packages are linked) as a user of a fresh organization A with the object
// ids of another organization B: A gets NotFound, PermissionDenied or an
// answer without B's data, and B's data stays unchanged (Auto). Every method
// has a registered case (Case, Auto, AutoWith) or a public reason (Public);
// Covered fails on a method without one. The cases register in init of
// non-test files, so the EE harness imports them with this package.
package tenancy

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Env is what a case gets: the server, organization A (new for every method)
// whose owner calls, organization B (one per Run) whose ids A sends, and
// their id maps (ids.go) with the ids of the seeds.
type Env struct {
	Srv        *werbottest.Server
	A, B       werbottest.Tenant
	AIDs, BIDs map[string]uuid.UUID
}

// CaseFunc checks method m of Env.Srv.
type CaseFunc func(t *testing.T, e Env, m protoreflect.MethodDescriptor)

// Seed inserts objects a method needs beyond Tenant into tn through sys (the
// werbot_system pool) and returns their ids by id map key: "<field>",
// "<Service>.<field>" or "<Service>.<Method>.<field>". Its keys win over the
// keys of the Tenant.
type Seed func(t testing.TB, sys *pgxpool.Pool, tn werbottest.Tenant) map[string]uuid.UUID

// entry is a registration: a case, or a public method's reason.
type entry struct {
	fn     CaseFunc
	reason string
}

// cases are the registrations by procedure ("/<package>.<Service>/<Method>").
var cases = map[string]entry{}

// Case registers fn for procedure; a nil fn or a second registration panics.
func Case(procedure string, fn CaseFunc) {
	if fn == nil {
		panic("tenancy: nil case for " + procedure)
	}
	register(procedure, entry{fn: fn})
}

// Public marks procedure as callable without an organization's data (no
// session, an instance-wide API) for reason, which must not be empty.
func Public(procedure, reason string) {
	if reason == "" {
		panic("tenancy: public " + procedure + " without a reason")
	}
	register(procedure, entry{reason: reason})
}

func register(procedure string, e entry) {
	if _, ok := cases[procedure]; ok {
		panic("tenancy: duplicate case for " + procedure)
	}
	cases[procedure] = e
}

// packages are the proto packages whose services Covered and Run walk.
var packages = []protoreflect.FullName{"werbot.v1", "werbot.ee.v1"}

// methods are the methods of every service of packages linked into the
// binary, by procedure.
func methods() map[string]protoreflect.MethodDescriptor {
	out := map[string]protoreflect.MethodDescriptor{}
	for _, pkg := range packages {
		protoregistry.GlobalFiles.RangeFilesByPackage(pkg, func(f protoreflect.FileDescriptor) bool {
			for i := range f.Services().Len() {
				ms := f.Services().Get(i).Methods()
				for j := range ms.Len() {
					out[procedure(ms.Get(j))] = ms.Get(j)
				}
			}
			return true
		})
	}
	return out
}

// procedure is the Connect procedure of m: "/<package>.<Service>/<Method>".
func procedure(m protoreflect.MethodDescriptor) string {
	return "/" + string(m.Parent().FullName()) + "/" + string(m.Name())
}

// Covered fails t for every method without a registration and every
// registration without a method.
func Covered(t *testing.T) {
	t.Helper()
	for _, err := range uncovered(methods(), cases) {
		t.Error(err)
	}
}

func uncovered(ms map[string]protoreflect.MethodDescriptor, cs map[string]entry) []error {
	var errs []error
	for _, p := range slices.Sorted(maps.Keys(ms)) {
		if _, ok := cs[p]; !ok {
			errs = append(errs, fmt.Errorf("tenancy: no case for %s", p))
		}
	}
	for _, p := range slices.Sorted(maps.Keys(cs)) {
		if _, ok := ms[p]; !ok {
			errs = append(errs, fmt.Errorf("tenancy: unknown procedure %s", p))
		}
	}
	return errs
}

// Run runs every registered case against srv, one subtest per procedure;
// public methods skip with their reason. B is created once, A anew for every
// method; seeds add their objects to both. The subtests run one after
// another: B's digest (Auto) spans a call, so a write to B by one method's
// call would fail the subtest of another method running at the same time.
func Run(t *testing.T, srv *werbottest.Server, seeds ...Seed) {
	t.Helper()
	ms := methods()
	b := srv.NewOrg(t, "b")
	quiet(t, srv.Pool, b)
	bIDs := tenantIDs(t, srv.Pool, b, seeds)
	for _, p := range slices.Sorted(maps.Keys(cases)) {
		e, m := cases[p], ms[p]
		t.Run(strings.TrimPrefix(p, "/"), func(t *testing.T) {
			switch {
			case m == nil:
				t.Fatalf("tenancy: unknown procedure %s", p)
			case e.fn == nil:
				t.Skip("public: " + e.reason)
			}
			a := srv.NewOrg(t, "a")
			e.fn(t, Env{Srv: srv, A: a, B: b, AIDs: tenantIDs(t, srv.Pool, a, seeds), BIDs: bIDs}, m)
		})
	}
}

// quiet stops the background jobs that would write B's rows during a run on
// their own, so B's digest changes only by a call: the gateway instance looks
// alive for a day (session.end_lost ends the sessions of an instance silent
// for 2 minutes), the audit sink is disabled (audit.export records the
// error of its empty config every 5 s) and the hosts count as noticed of
// their expiry (host_cert.expiry, run on start too, marks every host whose
// certificate expires within its window).
func quiet(t testing.TB, sys *pgxpool.Pool, tn werbottest.Tenant) {
	t.Helper()
	ctx := t.Context()
	_, err := sys.Exec(ctx, "UPDATE gateway_instance SET last_seen_at = now() + interval '1 day' WHERE org_id = $1", tn.ID)
	require.NoError(t, err)
	_, err = sys.Exec(ctx, "UPDATE audit_sink SET enabled = false WHERE org_id = $1", tn.ID)
	require.NoError(t, err)
	_, err = sys.Exec(ctx, "UPDATE ssh_host SET expiry_notice_for = cert_expires_at WHERE org_id = $1", tn.ID)
	require.NoError(t, err)
}
