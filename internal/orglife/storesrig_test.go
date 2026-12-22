package orglife

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

const testSecret = "s3cr3t-of-the-bucket"

// ownFake is a bucket of a customer: fakes3 behind TLS, since the endpoint of an
// own bucket is https.
type ownFake struct {
	*fakes3.Server
	url    string
	client *http.Client // reaches every ownFake, also on loopback
}

func newOwnFake(t *testing.T) *ownFake {
	t.Helper()
	f := fakes3.New(t)
	front := httptest.NewTLSServer(f.Config.Handler)
	t.Cleanup(front.Close)
	return &ownFake{f, front.URL, front.Client()}
}

func (f *ownFake) settings() StorageSettings {
	return StorageSettings{Endpoint: f.url, Bucket: fakes3.Bucket, AccessKey: "AKTEST"}
}

// storesRig is two organizations without own buckets, a file store of the
// installation and one server.
type storesRig struct {
	*rig
	install *recstore.FS
	files   string   // where install has them
	fake    *ownFake // for either organization
	stores  *Stores
	storage *Storage
	allow   func(context.Context, uuid.UUID) error // nil: an own bucket is allowed
	asked   int                                    // calls of allowOwn
}

func newStoresRig(t *testing.T) *storesRig {
	t.Helper()
	pool, _ := dbtest.New(t)
	r := &storesRig{rig: &rig{pool: pool, sys: dbtest.SystemPool(t, pool), box: newBox(t, 1)}, fake: newOwnFake(t)}
	r.a, r.b = dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	r.files = t.TempDir()
	r.install = recstore.NewFS(r.files)
	r.stores = r.replica(t)
	r.storage = NewStorage(pool, r.stores)
	return r
}

// replica is the Stores of one more server.
func (r *storesRig) replica(t *testing.T) *Stores {
	t.Helper()
	return NewStores(r.keys(t, r.box), r.install, "fs", r.fake.client, func(ctx context.Context, orgID uuid.UUID) error {
		r.asked++
		if r.allow == nil {
			return nil
		}
		return r.allow(ctx, orgID)
	})
}

func as(t testing.TB, tn dbtest.Tenant, role string) context.Context {
	t.Helper()
	user := map[string]uuid.UUID{principal.RoleOwner: tn.Owner, principal.RoleAdmin: tn.Admin, principal.RoleMember: tn.Member}[role]
	return principal.With(t.Context(), principal.Principal{OrgID: tn.ID, UserID: user, Role: role})
}

func owner(t testing.TB, tn dbtest.Tenant) context.Context { return as(t, tn, principal.RoleOwner) }

// set makes in the own bucket of tn, which must work.
func (r *storesRig) set(t *testing.T, tn dbtest.Tenant, in StorageSettings) StorageChange {
	t.Helper()
	out, err := r.storage.Set(owner(t, tn), in, testSecret)
	require.NoError(t, err)
	return out
}

// row is the settings of org as text, "" without them.
func (r *storesRig) row(t *testing.T, org uuid.UUID) string {
	t.Helper()
	return one[string](t, r.rig, "SELECT coalesce(max(s::text), '') FROM org_storage s WHERE org_id = $1", org)
}

// events are the audit events of org about its storage, with their data.
func (r *storesRig) events(t *testing.T, org uuid.UUID) (out []string) {
	t.Helper()
	require.NoError(t, json.Unmarshal([]byte(one[string](t, r.rig, `SELECT coalesce(json_agg(action || ' ' || target_type || ' ' || data ORDER BY id), '[]')::text
		FROM audit_event WHERE org_id = $1 AND action LIKE 'org_storage.%'`, org)), &out))
	return out
}

// recording adds a recording of tn that lies in a store of kind.
func (r *storesRig) recording(t *testing.T, tn dbtest.Tenant, kind string) {
	t.Helper()
	r.exec(t, `WITH s AS (INSERT INTO session SELECT (jsonb_populate_record(s, jsonb_build_object('id', gen_random_uuid()))).* FROM session s WHERE id = $1 RETURNING id, org_id)
		INSERT INTO recording (session_id, org_id, store) SELECT id, org_id, $2 FROM s`, tn.Session, kind)
}

// lines are the requests f got, without the name of its bucket.
func (f *ownFake) lines() (out []string) {
	for _, l := range f.Lines() {
		out = append(out, strings.Replace(l, "/"+fakes3.Bucket, "", 1))
	}
	return out
}

// methods are the methods of the requests f got.
func (f *ownFake) methods() (out []string) {
	for _, l := range f.lines() {
		method, _, _ := strings.Cut(l, " ")
		out = append(out, method)
	}
	return out
}
