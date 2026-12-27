package system_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/system"
)

// TestBeforeSetup: until somebody has set up the installation, a server on another
// database or address records it and works. WERBOT_OUTBOUND=off and an installation that
// was first started with it stay held.
func TestBeforeSetup(t *testing.T) {
	d := newMarksDB(t)
	with := func(edit func(*system.Binding)) *system.Binding {
		b := d.now
		edit(&b)
		return &b
	}
	for name, tc := range map[string]struct {
		recorded    *system.Binding
		off         bool
		held        string
		changed     []string
		unconfirmed bool
		same        bool // the recorded marks stay
	}{
		"another cluster":      {recorded: with(func(b *system.Binding) { b.Cluster = "1" }), changed: []string{"cluster"}},
		"another database":     {recorded: with(func(b *system.Binding) { b.Database++ }), changed: []string{"database"}},
		"another table":        {recorded: with(func(b *system.Binding) { b.Table++ }), changed: []string{"table"}},
		"another address":      {recorded: with(func(b *system.Binding) { b.Address = "x" }), changed: []string{"address"}},
		"no cluster, address":  {recorded: with(func(b *system.Binding) { b.Cluster, b.Address = "", "x" }), changed: []string{"address"}},
		"the same":             {recorded: &d.now, same: true},
		"another address, off": {recorded: with(func(b *system.Binding) { b.Address = "x" }), off: true, held: system.HeldSwitchedOff, changed: []string{"address"}, same: true},
		"never confirmed":      {recorded: &system.Binding{}, held: system.HeldNeverConfirmed, unconfirmed: true, same: true},
	} {
		t.Run(name, func(t *testing.T) {
			d.setUp(t, false)
			d.set(t, asJSON(t, tc.recorded), "")
			inst := d.inst
			inst.OutboundOff = tc.off
			look, _, err := inst.Look(t.Context())
			require.NoError(t, err)
			s, _, err := inst.Start(t.Context())
			require.NoError(t, err)
			assert.Equal(t, look.Held, s.Held)
			assert.Equal(t, tc.held, s.Held)
			assert.Equal(t, tc.changed, s.Changed)
			assert.Equal(t, tc.unconfirmed, s.Unconfirmed)
			assert.Equal(t, *tc.recorded, s.Recorded, "what it was before")
			assert.False(t, s.First)
			want := &d.now
			if tc.same {
				want = tc.recorded
			}
			bound, stopped := d.stored(t)
			assert.JSONEq(t, asJSON(t, want), bound)
			assert.Equal(t, tc.held != "", stopped != "")
			if tc.held != "" {
				return
			}
			s, _, err = inst.Start(t.Context())
			require.NoError(t, err)
			assert.Empty(t, s.Changed, "recorded once")
			d.setUp(t, true)
			inst.Address = "later.example.test"
			s, _, err = inst.Start(t.Context())
			require.NoError(t, err)
			assert.Equal(t, system.HeldChanged, s.Held, "after Setup")
		})
	}
}

// The end of WERBOT_OUTBOUND=off before the setup ends the stop too, under the new address.
func TestBeforeSetupAfterOff(t *testing.T) {
	d := newMarksDB(t)
	d.setUp(t, false)
	before := d.now
	before.Address = "before.example.test"
	d.set(t, asJSON(t, before), "")
	off := d.inst
	off.OutboundOff = true
	_, _, err := off.Start(t.Context())
	require.NoError(t, err)
	s, _, err := d.inst.Start(t.Context())
	require.NoError(t, err)
	assert.Empty(t, s.Held)
	bound, stopped := d.stored(t)
	assert.JSONEq(t, asJSON(t, d.now), bound)
	assert.Empty(t, stopped)
}

// A cluster number that cannot be read is no other one before the setup either.
func TestBeforeSetupClusterUnreadable(t *testing.T) {
	d := newMarksDB(t)
	d.setUp(t, false)
	d.set(t, asJSON(t, d.now), "")
	dbtest.ExecIn(t, d.pool.Config().ConnConfig.Database, "REVOKE EXECUTE ON FUNCTION pg_control_system() FROM PUBLIC")
	s, unread, err := d.inst.Start(t.Context())
	require.NoError(t, err)
	require.Error(t, unread)
	assert.Empty(t, s.Held)
	assert.Empty(t, s.Changed)
	bound, _ := d.stored(t)
	assert.JSONEq(t, asJSON(t, d.now), bound)
}

// An organization or an account makes an installation one that is set up, whatever has
// created it.
func TestSetUpByData(t *testing.T) {
	for name, only := range map[string]string{"organization": "users", "account": "organization"} {
		t.Run(name, func(t *testing.T) {
			d := newMarksDB(t)
			d.setUp(t, false)
			before := d.now
			before.Address = "before.example.test"
			d.set(t, asJSON(t, before), "")
			org := dbtest.Org(t, d.pool)
			if name == "account" {
				dbtest.User(t, d.pool, org, "member")
			}
			_, err := d.sys.Exec(t.Context(), "DELETE FROM "+only)
			require.NoError(t, err)
			require.Equal(t, 1, d.count(t, "SELECT (SELECT count(*) FROM users) + (SELECT count(*) FROM organization)"))
			s, _, err := d.inst.Start(t.Context())
			require.NoError(t, err)
			assert.Equal(t, system.HeldChanged, s.Held)
		})
	}
}

// TestSetupMeanwhile: a server under another address that starts while another replica
// sets up the installation waits for the end of the setup and is held then. When the setup
// fails, it works.
func TestSetupMeanwhile(t *testing.T) {
	d := newMarksDB(t)
	before := d.now
	before.Address = "before.example.test"
	for name, done := range map[string]bool{"set up": true, "failed": false} {
		t.Run(name, func(t *testing.T) {
			d.setUp(t, false)
			d.set(t, asJSON(t, before), "")
			tx, err := d.sys.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(t.Context()) }()
			_, err = tx.Exec(t.Context(), "UPDATE installation SET setup_at = now()")
			require.NoError(t, err)
			started := make(chan system.Standing, 1)
			go func() {
				s, _, err := d.inst.Start(t.Context())
				assert.NoError(t, err)
				started <- s
			}()
			login := dbtest.LoginPool(t, d.pool)
			require.Eventually(t, func() bool {
				var n int
				err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n)
				return err == nil && n == 1
			}, 10*time.Second, 20*time.Millisecond, "the start waits for the setup")
			want, bound := "", d.now
			if done {
				require.NoError(t, tx.Commit(t.Context()))
				want, bound = system.HeldChanged, before
			} else {
				require.NoError(t, tx.Rollback(t.Context()))
			}
			s := <-started
			assert.Equal(t, want, s.Held)
			assert.Equal(t, []string{"address"}, s.Changed)
			stored, _ := d.stored(t)
			assert.JSONEq(t, asJSON(t, bound), stored)
		})
	}
}
