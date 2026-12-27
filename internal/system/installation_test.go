package system_test

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/system"
)

const ourAddress = "werbot.example.test"

// marksDB is an installation that is set up, with its two columns as JSON; "": NULL.
type marksDB struct {
	pool, sys *pgxpool.Pool
	inst      system.Installation
	now       system.Binding
}

func newMarksDB(t *testing.T) marksDB {
	t.Helper()
	pool, _ := dbtest.New(t)
	d := marksDB{pool: pool, sys: dbtest.SystemPool(t, pool), inst: system.Installation{Pool: pool, Address: ourAddress}}
	s, unread, err := d.inst.Look(t.Context())
	require.NoError(t, err)
	require.NoError(t, unread)
	d.now = s.Now
	d.setUp(t, true)
	assert.NotEmpty(t, d.now.Cluster)
	assert.NotZero(t, d.now.Database)
	assert.NotZero(t, d.now.Table)
	assert.Equal(t, ourAddress, d.now.Address)
	return d
}

func (d marksDB) set(t *testing.T, bound, stopped string) {
	t.Helper()
	_, err := d.sys.Exec(t.Context(), "UPDATE installation SET bound_to = nullif($1, '')::jsonb, stopped = nullif($2, '')::jsonb", bound, stopped)
	require.NoError(t, err)
}

// setUp marks the installation as set up, or as one that nobody has set up yet.
func (d marksDB) setUp(t *testing.T, done bool) {
	t.Helper()
	_, err := d.sys.Exec(t.Context(), "UPDATE installation SET setup_at = CASE WHEN $1 THEN now() END", done)
	require.NoError(t, err)
}

func (d marksDB) stored(t *testing.T) (bound, stopped string) {
	t.Helper()
	require.NoError(t, d.sys.QueryRow(t.Context(), "SELECT coalesce(bound_to::text, ''), coalesce(stopped::text, '') FROM installation").Scan(&bound, &stopped))
	return bound, stopped
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// TestCompareBinding: what a server does at its start for each state of the recorded
// marks, and what it stores. Look says the same and stores nothing.
func TestCompareBinding(t *testing.T) {
	d := newMarksDB(t)
	with := func(edit func(*system.Binding)) *system.Binding {
		b := d.now
		edit(&b)
		return &b
	}
	noCluster := with(func(b *system.Binding) { b.Cluster = "" })
	allOthers := &system.Binding{Cluster: "1", Database: 1, Table: 1, Address: "other.example.test"}
	for name, tc := range map[string]struct {
		recorded    *system.Binding // nil: NULL
		off         bool
		held        string
		changed     []string
		unconfirmed bool
		first       bool
		after       *system.Binding // nil: as recorded
	}{
		"nothing recorded":             {first: true, after: &d.now},
		"nothing recorded, off":        {off: true, held: system.HeldSwitchedOff, unconfirmed: true, after: &system.Binding{}},
		"never confirmed":              {recorded: &system.Binding{}, held: system.HeldNeverConfirmed, unconfirmed: true},
		"never confirmed, off":         {recorded: &system.Binding{}, off: true, held: system.HeldSwitchedOff, unconfirmed: true},
		"the same":                     {recorded: &d.now},
		"the same, off":                {recorded: &d.now, off: true, held: system.HeldSwitchedOff},
		"another cluster":              {recorded: with(func(b *system.Binding) { b.Cluster = "1" }), held: system.HeldChanged, changed: []string{"cluster"}, unconfirmed: true},
		"another database":             {recorded: with(func(b *system.Binding) { b.Database++ }), held: system.HeldChanged, changed: []string{"database"}, unconfirmed: true},
		"another table":                {recorded: with(func(b *system.Binding) { b.Table++ }), held: system.HeldChanged, changed: []string{"table"}, unconfirmed: true},
		"another address":              {recorded: with(func(b *system.Binding) { b.Address += ":8080" }), held: system.HeldChanged, changed: []string{"address"}, unconfirmed: true},
		"all others":                   {recorded: allOthers, held: system.HeldChanged, changed: []string{"cluster", "database", "table", "address"}, unconfirmed: true},
		"another address, off":         {recorded: with(func(b *system.Binding) { b.Address = "x" }), off: true, held: system.HeldSwitchedOff, changed: []string{"address"}, unconfirmed: true},
		"no cluster recorded":          {recorded: noCluster, after: &d.now},
		"no cluster recorded, off":     {recorded: noCluster, off: true, held: system.HeldSwitchedOff},
		"no cluster and another table": {recorded: with(func(b *system.Binding) { b.Cluster = ""; b.Table++ }), held: system.HeldChanged, changed: []string{"table"}, unconfirmed: true},
	} {
		t.Run(name, func(t *testing.T) {
			recorded := ""
			if tc.recorded != nil {
				recorded = asJSON(t, tc.recorded)
			}
			d.set(t, recorded, "")
			inst := d.inst
			inst.OutboundOff = tc.off
			check := func(s system.Standing, unread, err error) {
				t.Helper()
				require.NoError(t, err)
				assert.NoError(t, unread)
				assert.Equal(t, tc.held, s.Held)
				assert.Equal(t, tc.changed, s.Changed)
				assert.Equal(t, tc.unconfirmed, s.Unconfirmed)
				assert.Equal(t, tc.first, s.First)
				assert.Equal(t, d.now, s.Now)
			}
			before, _ := d.stored(t)
			check(inst.Look(t.Context()))
			bound, stopped := d.stored(t)
			assert.Equal(t, before, bound, "Look stores nothing")
			assert.Empty(t, stopped)

			check(inst.Start(t.Context()))
			want := tc.after
			if want == nil {
				want = tc.recorded
			}
			bound, stopped = d.stored(t)
			assert.JSONEq(t, asJSON(t, want), bound)
			assert.Equal(t, tc.held != "", stopped != "")
		})
	}
}

// TestRecordOnce: servers that start at once on an installation without marks record
// them once; one under another address is held then.
func TestRecordOnce(t *testing.T) {
	d := newMarksDB(t)
	start := func(insts ...system.Installation) []system.Standing {
		out := make([]system.Standing, len(insts))
		var wg sync.WaitGroup
		for n, inst := range insts {
			wg.Go(func() {
				var err error
				out[n], _, err = inst.Start(t.Context())
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		return out
	}
	other := d.inst
	other.Address = "other.example.test"
	for range 10 {
		d.set(t, "", "")
		firsts := 0
		for _, s := range start(d.inst, d.inst, d.inst) {
			assert.Empty(t, s.Held)
			if s.First {
				firsts++
			}
		}
		assert.Equal(t, 1, firsts)

		d.set(t, "", "")
		held := 0
		got := start(d.inst, other)
		for _, s := range got {
			if s.Held == system.HeldChanged {
				held++
			}
		}
		assert.Equal(t, 1, held, "%+v", got)
	}
}

// A start with nothing to record does not wait for a lock of the row.
func TestStartTakesNoLock(t *testing.T) {
	d := newMarksDB(t)
	_, _, err := d.inst.Start(t.Context())
	require.NoError(t, err)
	tx, err := d.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), "SELECT 1 FROM installation FOR UPDATE")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, _, err := d.inst.Start(t.Context()); done <- err }()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Error("the start waits for the lock")
	}
}

// TestClusterUnreadable: a server that may not read the cluster number compares the
// other marks, says why, and leaves the recorded number alone.
func TestClusterUnreadable(t *testing.T) {
	d := newMarksDB(t)
	dbtest.ExecIn(t, d.pool.Config().ConnConfig.Database, "REVOKE EXECUTE ON FUNCTION pg_control_system() FROM PUBLIC")
	start := func(recorded string) system.Standing {
		t.Helper()
		d.set(t, recorded, "")
		s, unread, err := d.inst.Start(t.Context())
		require.NoError(t, err)
		require.ErrorContains(t, unread, "pg_control_system")
		return s
	}
	s := start("")
	assert.True(t, s.First)
	bound, _ := d.stored(t)
	assert.NotContains(t, bound, "cluster")

	s = start(asJSON(t, d.now))
	assert.Empty(t, s.Held)
	bound, _ = d.stored(t)
	assert.JSONEq(t, asJSON(t, d.now), bound)

	other := d.now
	other.Database++
	s = start(asJSON(t, other))
	assert.Equal(t, []string{"database"}, s.Changed)
	assert.Equal(t, system.HeldChanged, s.Held)
}

// A database that does not answer is no unreadable number: the start fails.
func TestInstallationDatabaseLost(t *testing.T) {
	pool, _ := dbtest.New(t)
	lost, outage := dbtest.WithOutage(t, pool)
	outage.Lose("pg_control_system", true)
	_, unread, err := system.Installation{Pool: lost, Address: ourAddress}.Start(t.Context())
	require.Error(t, err)
	assert.True(t, dbx.Lost(err), "%v", err)
	assert.NoError(t, unread)
}

// A cluster number that does not come in time, or for an error of the server itself, is no
// unreadable one either.
func TestInstallationClusterTimeout(t *testing.T) {
	d := newMarksDB(t)
	dbtest.ExecIn(t, d.pool.Config().ConnConfig.Database, "ALTER FUNCTION pg_control_system() RENAME TO pg_control_system_before")
	for _, code := range []string{"57014", "53200", "58030"} {
		dbtest.ExecIn(t, d.pool.Config().ConnConfig.Database, `CREATE OR REPLACE FUNCTION pg_catalog.pg_control_system(
			OUT pg_control_version int, OUT catalog_version_no int, OUT system_identifier bigint, OUT pg_control_last_modified timestamptz)
			LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no answer' USING ERRCODE = '`+code+`'; END $$`)
		d.pool.Reset() // its prepared statements know the function by its number
		_, unread, err := d.inst.Start(t.Context())
		require.ErrorContains(t, err, code)
		assert.NoError(t, unread)
		bound, stopped := d.stored(t)
		assert.Empty(t, bound+stopped)
	}
}

// Where the control file is not on the disk of the server the number never comes: a
// warning, as for a refusal.
func TestClusterWithoutControlFile(t *testing.T) {
	d := newMarksDB(t)
	dbtest.ExecIn(t, d.pool.Config().ConnConfig.Database, "ALTER FUNCTION pg_control_system() RENAME TO pg_control_system_before", `CREATE FUNCTION pg_catalog.pg_control_system(
		OUT pg_control_version int, OUT catalog_version_no int, OUT system_identifier bigint, OUT pg_control_last_modified timestamptz)
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no file' USING ERRCODE = '58P01'; END $$`)
	d.pool.Reset()
	s, unread, err := d.inst.Start(t.Context())
	require.NoError(t, err)
	require.ErrorContains(t, unread, "58P01")
	assert.Empty(t, s.Held)
}
