package orglife

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// moves gives the installation the directory dir as its storage.
func (r *purgerRig) moves(t *testing.T, dir string) {
	t.Helper()
	r.purger = r.newPurger(NewStores(r.keys(t, r.box), recstore.NewFS(dir), "fs", r.ownBkt.client, func(context.Context, uuid.UUID) error { return nil }))
}

// s3Place is recorded for the bucket of f.
func s3Place(f *fakes3.Server) string { return "s3:" + f.URL + "/" + fakes3.Bucket }

func (r *purgerRig) prefixes() []any {
	return []any{"orgs/" + r.a.ID.String() + "/", r.a.ID.String() + "/"}
}

// TestPurgeNamesLockedObjectsOfFormerStorage: objects that a lock keeps in a storage are
// named when the purge ends with another one: here the operator set back the storage that
// the purge waited for.
func TestPurgeNamesLockedObjectsOfFormerStorage(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.fake.Find(purgeKeys(r.a)[0], "").Hold = true
	r.exec(t, "UPDATE recording SET store = 'fs' WHERE org_id = $1", r.a.ID)
	require.False(t, r.run(t))
	require.Equal(t, []string{blocked + "former_storage"}, r.events(t))

	r.moves(t, t.TempDir())
	require.False(t, r.run(t))
	require.True(t, r.gone(t))
	require.Equal(t, 1, r.ofA())
	assert.Equal(t, 1.0, r.purged(t)["objects_locked"])
	assert.Equal(t, map[string]any{"store": s3Place(r.fake), "recordings": 0.0, "exports": 0.0, "objects_locked": 1.0, "prefixes": r.prefixes()},
		leftIn(t, r, 0, 1))
}

// TestPurgeWaitsForStorageThatChanged: a purge that finds another storage than at its
// begin, of another kind or of the same, waits until the first one is empty, for objects
// can still be there: here one that came after the first look. It names the place.
func TestPurgeWaitsForStorageThatChanged(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]func(*testing.T, *purgerRig){
		"another kind": func(t *testing.T, r *purgerRig) { r.moves(t, t.TempDir()) },
		"another bucket": func(t *testing.T, r *purgerRig) {
			r.fake = fakes3.New(t)
			r.purger = r.newPurger(r.replica(t, "s3"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			r.holds = func(int) ([]recordings.Window, error) {
				if r.rig.named(t, r.a.ID)["session"] > 0 || !r.begun(t) {
					return nil, nil
				}
				r.put(t, purgeKeys(r.a)[1], "late") // the rows are gone, the second look comes next
				return nil, errors.New("the server ends")
			}
			require.False(t, r.run(t))
			require.Equal(t, 1, r.ofA())
			first, stores := r.fake, r.stores
			r.holds = nil
			r.events(t)

			move(t, r)
			require.False(t, r.run(t))
			require.False(t, r.gone(t), "the object is still there")
			at := one[map[string]any](t, r.rig, "SELECT data->'stores'->0 FROM audit_event WHERE action = 'organization.purge_blocked'")
			assert.Equal(t, []any{s3Place(first), r.prefixes()}, []any{at["store"], at["prefixes"]})
			assert.Equal(t, []string{blocked + "former_storage"}, r.events(t))

			r.fake, r.purger = first, r.newPurger(stores)
			require.False(t, r.run(t))
			require.True(t, r.gone(t))
			assert.Zero(t, r.ofA())
		})
	}
}

// TestPurgeOfTwoServers: a server that stood still before the key step goes on after another
// one did all but the end. What that one found in a former storage still counts.
func TestPurgeOfTwoServers(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.exec(t, "UPDATE recording SET store = 'fs' WHERE org_id = $1", r.a.ID)
	slow, stands, goesOn, looks := r.newPurger(r.replica(t, "s3")), make(chan struct{}), make(chan struct{}), 0
	slow.deps.Holds = func(context.Context) ([]recordings.Window, error) {
		if looks++; looks == 6 { // two of the begin, hooks, objects, jobs
			close(stands)
			<-goesOn
		}
		return nil, nil
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = slow.Run(t.Context()) }()
	<-stands
	require.False(t, r.run(t))
	require.Equal(t, []string{blocked + "former_storage"}, r.events(t))
	close(goesOn)
	<-done
	require.False(t, r.gone(t))
	assert.NotContains(t, r.events(t), purgedOrg)
	r.abandon(t, "fs")
	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.Equal(t, "fs", leftIn(t, r, 0, 1)["store"])
}
