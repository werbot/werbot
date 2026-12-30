package session_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

func (e recEnv) retain(t *testing.T, stores session.Stores, locks *session.Locks) (int, error) {
	t.Helper()
	return session.ApplyRecordingRetention(t.Context(), e.pool, stores, e.keys, locks, nil, time.Now(), nil)
}

// here reports whether the first chunk of e is in the store of kind and enc.
func (e recEnv) here(t *testing.T, stores session.Stores, kind string, enc int16) bool {
	t.Helper()
	s, err := stores.For(t.Context(), e.f.OrgID, kind, enc)
	require.NoError(t, err)
	return e.body(t, s, 0) != ""
}

// TestRetentionUsesRecordingStore: each recording goes from the store it lies
// in, at the versions of its row: one that v1.2.0 made, a sealed one and one in
// the own bucket. Objects of the same names in another store stay, and so does a
// version that Werbot did not write. Each request to the bucket has a limit and
// is made without a shared database connection. B is not touched until it is due.
func TestRetentionUsesRecordingStore(t *testing.T) {
	a, b, p, ofA, ofB := twoBuckets(t)
	type place struct {
		kind string
		enc  int16
	}
	places := []place{{"fs", 0}, {"fs", 1}, {bucketA, 1}}
	due := make([]recEnv, len(places))
	for i, at := range places {
		due[i] = a.old(t, p, at.kind, at.enc, "2 days")
		for _, other := range places { // the same names elsewhere
			if other != at {
				s, err := p.For(t.Context(), a.f.OrgID, other.kind, other.enc)
				require.NoError(t, err)
				_, err = s.Put(t.Context(), a.f.OrgID, due[i].sid, 0, []byte("another"))
				require.NoError(t, err)
			}
		}
	}
	young := a.old(t, p, bucketA, 1, "1 hour")
	ofRow := due[2]
	own, err := p.For(t.Context(), a.f.OrgID, bucketA, 1)
	require.NoError(t, err)
	foreign, err := own.Put(t.Context(), a.f.OrgID, ofRow.sid, 0, []byte("written around Werbot"))
	require.NoError(t, err)
	inB := []recEnv{b.old(t, p, "fs", 0, "2 days"), b.old(t, p, "fs", 1, "2 days"), b.old(t, p, bucketB, 1, "2 days")}
	before, objectsOfB := b.snapshot(t, b.f.OrgID), ofB.Count("")
	a.keep1Day(t)
	p.deadline, p.opened = nil, nil
	for _, f := range []*fakes3.Server{ofA, ofB} {
		f.Intercept = func(http.ResponseWriter, *http.Request) bool {
			assert.Zero(t, a.pool.Stat().AcquiredConns(), "no shared connection waits for a bucket")
			return false
		}
	}

	n, err := a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Equal(t, []bool{true, true}, p.deadline, "the versions, then the chunk after the last one, each with a limit")
	assert.Equal(t, []bool{true}, p.opened)
	for i, at := range places {
		assert.False(t, due[i].hasRecording(t))
		for _, other := range places {
			stays := other != at || at.kind == bucketA // there the foreign version
			assert.Equal(t, stays, due[i].here(t, p, other.kind, other.enc), "recording of %v at %v", at, other)
		}
	}
	key := own.Key(a.f.OrgID, ofRow.sid, 0)
	assert.NotNil(t, ofA.Find(key, foreign), "a version that is not of the row")
	assert.True(t, young.hasRecording(t))
	assert.Equal(t, 2, young.objects(ofA))
	assert.Equal(t, before, b.snapshot(t, b.f.OrgID))
	assert.Equal(t, objectsOfB, ofB.Count(""))

	b.keep1Day(t)
	n, err = a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, n, "positive control: B is due now")
	assert.Zero(t, ofB.Count(""))
	assert.False(t, inB[0].here(t, p, "fs", 0) || inB[1].here(t, p, "fs", 1))
}

// TestRetentionWithoutOwnBucket: while the own bucket of A is removed, is
// another one, or its settings or secret cannot be read, more than two pages of
// recordings in it stay as they are and nobody asks any bucket for them. The
// younger recordings of A in the storage of the installation and those of B go,
// with one warning. Only a database that does not answer fails the pass. With
// the bucket back the rest goes.
func TestRetentionWithoutOwnBucket(t *testing.T) {
	other, _ := fakeBucket(t, bucketB)
	for name, tc := range map[string]struct {
		change func(p lockable, org uuid.UUID)
		fails  string
	}{
		"removed": {change: func(p lockable, org uuid.UUID) { delete(p.own, org) }},
		"another": {change: func(p lockable, org uuid.UUID) { p.own[org] = other }},
		"secret":  {change: func(p lockable, _ uuid.UUID) { p.fail = fmt.Errorf("secret: %w", orgkey.ErrNoKey) }},
		"database": {change: func(p lockable, _ uuid.UUID) { p.fail = fmt.Errorf("settings: %w", &pgconn.PgError{Message: "down"}) },
			fails: "down"},
	} {
		t.Run(name, func(t *testing.T) {
			a, b, p, ofA, ofB := twoBuckets(t)
			warned := warnings(t)
			own := p.own[a.f.OrgID]
			a.oldMany(t, bucketA, 250)
			withObjects := a.old(t, p, bucketA, 1, "8 days")
			a.oldMany(t, "fs", 120)
			inB := b.old(t, p, bucketB, 1, "2 days")
			a.keep1Day(t)
			b.keep1Day(t)
			requests := len(ofA.Lines())
			failing := &failOwnOf{lockable: p, org: a.f.OrgID}
			tc.change(p, a.f.OrgID)
			failing.err, p.fail = p.fail, nil

			n, err := a.retain(t, failing, nil)
			if tc.fails == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.fails, "the job is repeated")
			}
			assert.Equal(t, 121, n)
			assert.Equal(t, [2]int{251, 0}, [2]int{a.rows(t, bucketA), a.rows(t, "fs")})
			assert.False(t, inB.hasRecording(t))
			assert.Zero(t, inB.objects(ofB))
			assert.Len(t, ofA.Lines(), requests, "no request to the bucket")
			assert.Equal(t, 1, failing.asked, "the settings of A are asked for once")
			lines, text := warned(a.f.OrgID)
			assert.Equal(t, 1, lines, text)
			lines, text = warned(b.f.OrgID)
			assert.Zero(t, lines, text)
			for _, ev := range a.retentionEvents(t, a.f.OrgID) {
				assert.NotZero(t, ev["count"], "nothing is said of a page that deleted nothing")
				assert.Zero(t, ev["failed"])
			}

			p.own[a.f.OrgID], failing.err = own, nil
			n, err = a.retain(t, failing, nil)
			require.NoError(t, err)
			assert.Equal(t, 251, n)
			assert.Zero(t, a.rows(t, bucketA))
			assert.Zero(t, withObjects.objects(ofA))
			lines, text = warned(a.f.OrgID)
			assert.Zero(t, lines, text)
		})
	}
}

// failOwnOf fails For of an own bucket of org with err and counts the calls.
type failOwnOf struct {
	lockable
	org   uuid.UUID
	err   error
	asked int
}

func (s *failOwnOf) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	if org == s.org && kind == bucketA {
		s.asked++
		if s.err != nil {
			return nil, s.err
		}
	}
	return s.lockable.For(ctx, org, kind, enc)
}

// TestRetentionLostKey (carry T7b): a sealed recording whose data key is
// missing, damaged, not known or replaced is not taken for expired although it
// is due: its row and objects stay, wherever it lies, with one warning. More
// than two pages of them hold up nothing: a recording that v1.2.0 made goes,
// for it has no key, and B goes on. With the key back they are deleted.
func TestRetentionLostKey(t *testing.T) {
	broken := map[string]func(recEnv, *testing.T) func(){
		"replaced": func(e recEnv, t *testing.T) func() { return e.replaceKey(t) },
	}
	for name, sql := range badKeys {
		broken[name] = func(e recEnv, t *testing.T) func() { return e.breakKey(t, sql) }
	}
	for name, breakIt := range broken {
		t.Run(name, func(t *testing.T) {
			a, b, p, ofA, _ := twoBuckets(t)
			warned := warnings(t)
			a.oldMany(t, "fs", 250)
			sealed, own, plain := a.old(t, p, "fs", 1, "2 days"), a.old(t, p, bucketA, 1, "2 days"), a.old(t, p, "fs", 0, "2 days")
			inB := b.old(t, p, "fs", 1, "2 days")
			a.keep1Day(t)
			b.keep1Day(t)
			restore := breakIt(a, t)
			a.keys = orgKeys(t, a.pool, a.box)
			b.keys = a.keys

			reg := metrics.NewRegistry()
			n, err := session.ApplyRecordingRetention(t.Context(), a.pool, p, a.keys, nil, nil, time.Now(), reg)
			require.NoError(t, err)
			assert.Equal(t, 2, n)
			assert.Equal(t, `werbot_recording_retention_skipped_total{reason="left_out"} 252`, skipped(t, reg, "left_out"))
			assert.False(t, plain.hasRecording(t) || inB.hasRecording(t))
			assert.True(t, sealed.hasRecording(t) && own.hasRecording(t))
			assert.True(t, sealed.here(t, p, "fs", 1))
			assert.Equal(t, 2, own.objects(ofA))
			lines, text := warned(a.f.OrgID)
			assert.Equal(t, 1, lines, text)
			assert.Regexp(t, `left_out="?\[org:[0-9a-f]{8}\]`, text, "one key, looked at once")

			restore()
			a.keys.ForgetAll()
			n, err = a.retain(t, p, nil)
			require.NoError(t, err)
			assert.Equal(t, 252, n)
			assert.False(t, sealed.here(t, p, "fs", 1))
			assert.Zero(t, own.objects(ofA))
		})
	}
}
