package session_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestModuleStoreLegalHoldDenied: LockConfig says when the bucket refuses to read a
// legal hold, also of a bucket without a recording. Any other failure of that question
// and a bucket without Object Lock say nothing, and none of them makes LockConfig
// fail. The bucket of B answers for B alone.
func TestModuleStoreLegalHoldDenied(t *testing.T) {
	const locks = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
	a, b, _, ofA, ofB := twoBuckets(t)
	store := a.rec.ModuleStore()
	var status int
	var code string
	ofA.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has("legal-hold") || code == "" {
			return false
		}
		fakes3.Error(w, status, code)
		return true
	}
	denied := func(e recEnv) bool {
		t.Helper()
		c, err := store.LockConfig(tenancy.WithOrg(t.Context(), e.f.OrgID))
		require.NoError(t, err)
		return c.LegalHoldDenied
	}
	status, code = http.StatusForbidden, "AccessDenied"
	assert.False(t, denied(a), "without Object Lock nothing is asked")
	ofA.LockXML, ofB.LockXML = locks, locks
	assert.True(t, denied(a))
	assert.False(t, denied(b))
	for c, s := range map[string]int{"": 0, "NotImplemented": http.StatusNotImplemented, "NoSuchBucket": http.StatusNotFound} {
		status, code = s, c
		assert.False(t, denied(a), "code %q", c)
	}
}

// TestModuleStoreNotSent: a legal hold for which no request left is told apart from one
// whose bucket failed, which can have changed it. The text of the error names the cause.
func TestModuleStoreNotSent(t *testing.T) {
	// The SDK then pauses up to 50 and 100 ms before it repeats a request, not 2 and
	// 4 s, which can use up the 5 s of the request before the last answer.
	t.Setenv("AWS_NEW_RETRIES_2026", "true")
	a, b, p, ofA, _ := twoBuckets(t)
	own, store := a.old(t, p, bucketA, 1, "1 day"), a.rec.ModuleStore()
	inA, inB := tenancy.WithOrg(t.Context(), a.f.OrgID), tenancy.WithOrg(t.Context(), b.f.OrgID)
	found, err := store.Find(inA, a.f.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{own.sid}})
	require.NoError(t, err)
	o := found[0].Objects[0]
	for _, on := range []bool{true, false} {
		require.NoError(t, store.LegalHold(inA, o, on))
		err := store.LegalHold(inB, o, on)
		require.ErrorIs(t, err, recordings.ErrNotSent)
		require.EqualError(t, err, otherOrg)
		ofA.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			fakes3.Error(w, http.StatusServiceUnavailable, "ServiceUnavailable")
			return true
		}
		err = store.LegalHold(inA, o, on)
		require.ErrorContains(t, err, "ServiceUnavailable")
		require.NotErrorIs(t, err, recordings.ErrNotSent)
		ofA.Intercept = nil
	}
	bucket := p.own[a.f.OrgID]
	delete(p.own, a.f.OrgID)
	require.ErrorIs(t, store.LegalHold(inA, o, false), recordings.ErrNotSent, "the bucket is removed")
	p.own[a.f.OrgID] = bucket
}
