package system_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/system"
)

// TestStoppedColumn: a stop goes on over a restart, another copy begins its own, and
// only a server with the same marks that acts ends it.
func TestStoppedColumn(t *testing.T) {
	d := newMarksDB(t)
	yesterday := time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Second)
	other := d.now
	other.Address = "other.example.test"
	noCluster := d.now
	noCluster.Cluster = ""
	for name, tc := range map[string]struct {
		seen     system.Binding
		acts     bool
		wantSame bool // the stop of yesterday is there afterwards
		wantNone bool
	}{
		"held again":                        {seen: d.now, wantSame: true},
		"held again, cluster unread before": {seen: noCluster, wantSame: true},
		"held, the stop of another copy":    {seen: other},
		"acts":                              {seen: d.now, acts: true, wantNone: true},
		"acts beside another replica":       {seen: other, acts: true, wantSame: true},
	} {
		t.Run(name, func(t *testing.T) {
			recorded := "{}"
			if tc.acts {
				recorded = asJSON(t, d.now)
			}
			before := system.Stop{Since: yesterday, Seen: tc.seen}
			d.set(t, recorded, asJSON(t, before))
			s, _, err := d.inst.Start(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.acts, s.Held == "")
			_, stopped := d.stored(t)
			switch {
			case tc.wantNone:
				assert.Empty(t, stopped)
			case tc.wantSame:
				assert.JSONEq(t, asJSON(t, before), stopped)
			default:
				assert.WithinDuration(t, time.Now(), s.Since, time.Minute)
				assert.JSONEq(t, asJSON(t, system.Stop{Since: s.Since, Seen: d.now}), stopped)
			}
			if !tc.acts && tc.wantSame {
				assert.Equal(t, yesterday, s.Since.UTC())
			}
		})
	}
}

// TestGatewaysUntil: the first certificate that is still valid counts and those that
// ended since the stop, of all organizations, without the pool of the embedded gateways.
func TestGatewaysUntil(t *testing.T) {
	d := newMarksDB(t)
	since := time.Now().Add(-time.Hour).Truncate(time.Second)
	left := func() (time.Time, int64) {
		t.Helper()
		until, expired, err := d.inst.GatewaysLeft(t.Context(), since, nil)
		require.NoError(t, err)
		return until, expired
	}
	until, expired := left()
	assert.True(t, until.IsZero())
	assert.Zero(t, expired)

	instance := func(org uuid.UUID, pool string, ends time.Duration) time.Time {
		t.Helper()
		id := dbtest.Instance(t, d.pool, org, dbtest.Gateway(t, d.pool, org, pool))
		at := time.Now().Add(ends).Truncate(time.Second)
		_, err := d.sys.Exec(t.Context(), "UPDATE gateway_instance SET cert_expires_at = $2 WHERE id = $1", id, at)
		require.NoError(t, err)
		return at
	}
	a, b := dbtest.Org(t, d.pool), dbtest.Org(t, d.pool)
	instance(a, "local", time.Minute)
	instance(b, "local", -time.Minute)
	instance(a, "old", -2*time.Hour) // had ended before the stop
	until, expired = left()
	assert.True(t, until.IsZero())
	assert.Zero(t, expired)

	instance(a, "late", 5*time.Hour)
	first := instance(b, "first", 3*time.Hour)
	instance(b, "ended", -30*time.Minute)
	until, expired = left()
	assert.True(t, first.Equal(until), "%v", until)
	assert.EqualValues(t, 1, expired)
}

// werbot_app, the role of the work for an organization, reads the marks at most.
func TestAppCannotWriteMarks(t *testing.T) {
	d := newMarksDB(t)
	for _, column := range []string{"bound_to", "stopped"} {
		_, err := d.pool.Exec(t.Context(), "UPDATE installation SET "+column+" = '{}'")
		require.ErrorContains(t, err, "permission denied for table installation")
		_, err = d.sys.Exec(t.Context(), "UPDATE installation SET "+column+" = '{}'")
		require.NoError(t, err, "control")
	}
	bound, _ := d.stored(t)
	assert.Equal(t, "{}", strings.TrimSpace(bound))
}
