package recstore_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/recordings"
)

// replay answers the listings and the deletion with recorded answers of
// SeaweedFS 4.48, p/ standing for the prefix: before holds until the deletion,
// after from then on.
func replay(prefix, before, deleted, after string) func(http.ResponseWriter, *http.Request) bool {
	sent := false
	return func(w http.ResponseWriter, r *http.Request) bool {
		body := before
		switch {
		case r.URL.Query().Has("delete"):
			sent, body = true, "<DeleteResult>"+deleted+"</DeleteResult>"
		case !r.URL.Query().Has("versions"):
			return false // no retention or hold of a key that is not there
		case sent:
			body = after
		}
		if !strings.HasPrefix(body, "<DeleteResult>") {
			body = "<ListVersionsResult><IsTruncated>false</IsTruncated>" + body + "</ListVersionsResult>"
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(strings.ReplaceAll(body, "p/", prefix)))
		return true
	}
}

const (
	nullA   = `<Version><Key>p/a</Key><VersionId>null</VersionId></Version>`
	nullB   = `<Version><Key>p/b</Key><VersionId>null</VersionId></Version>`
	version = `<Version><Key>p/a</Key><VersionId>670c73e8f6c66a710a70511ec128c136</VersionId></Version>`
	marker  = `<DeleteMarker><Key>p/a</Key><VersionId>670c73e8ea9bedb55fe57d2928cce2ed</VersionId></DeleteMarker>`
)

func TestDeletePrefixRecordedAnswers(t *testing.T) {
	for name, c := range map[string]struct {
		before, deleted, after string
		count                  int
	}{
		"unversioned": {nullA + nullB, `<Deleted><Key>p/a</Key></Deleted><Deleted><Key>p/b</Key></Deleted>`, "", 2},
		"versioned":   {version, `<Deleted><Key>p/a</Key><VersionId>670c73e8f6c66a710a70511ec128c136</VersionId></Deleted>`, "", 1},
		"delete marker": {marker + version, `<Deleted><Key>p/a</Key><VersionId>670c73e8f6c66a710a70511ec128c136</VersionId></Deleted>` +
			`<Deleted><Key>p/a</Key><DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>670c73e8ea9bedb55fe57d2928cce2ed</DeleteMarkerVersionId></Deleted>`, "", 2},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			prefix := uuid.NewString() + "/"
			f.Intercept = replay(prefix, c.before, c.deleted, c.after)
			deleted, locked, err := s.DeletePrefix(t.Context(), prefix)
			require.NoError(t, err)
			assert.Equal(t, c.count, deleted)
			assert.Zero(t, locked)
		})
	}
}

// TestDeletePrefixListsAgain: what the store still lists after the deletions,
// confirmed or not, is an error unless a lock keeps it.
func TestDeletePrefixListsAgain(t *testing.T) {
	const confirmed = `<Deleted><Key>p/a</Key></Deleted>`
	for name, after := range map[string]string{"still there": nullA, "a new one": nullB, "unreadable": `<Version></Version></ListVersionsResult><broken`} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			prefix := uuid.NewString() + "/"
			f.Intercept = replay(prefix, nullA, confirmed, after)
			deleted, _, err := s.DeletePrefix(t.Context(), prefix)
			require.Error(t, err)
			assert.Equal(t, 1, deleted)
		})
	}
}

// TestDeletePrefixAnswerForms: both forms of confirmation, on a bucket with and
// without versions; the other organization stays.
func TestDeletePrefixAnswerForms(t *testing.T) {
	for name, c := range map[string]struct{ seaweed, unversioned bool }{
		"aws": {false, false}, "aws unversioned": {false, true}, "seaweedfs": {true, false}, "seaweedfs unversioned": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			f.SeaweedFS, f.Unversioned, f.PageSize = c.seaweed, c.unversioned, 1
			orgA, orgB := uuid.New(), uuid.New()
			orgObjects(t, s, orgA)
			orgObjects(t, s, orgB)
			prefix := "orgs/" + orgA.String() + "/"
			require.NoError(t, s.DeleteObject(t.Context(), prefix+"s/manifest.json"))
			want := 3 // two versions and a delete marker
			if c.unversioned {
				want = 1
			}
			held := recordings.Object{Key: prefix + "s/held.gz"}
			putObject(t, s, held.Key, "held")
			require.NoError(t, s.Retain(t.Context(), held, recordings.ModeCompliance, time.Now().Add(time.Hour)))

			deleted, locked, err := s.DeletePrefix(t.Context(), prefix)
			require.NoError(t, err)
			assert.Equal(t, want, deleted)
			assert.Equal(t, 1, locked)
			assert.Equal(t, 1, f.Count(prefix))
			assertOrg(t, s, orgA, false, true)
			assertOrg(t, s, orgB, true, true)
		})
	}
}

// TestDeletePrefixLockOfTheRefusedVersion: a refused "null" version is locked
// only when it is held itself, not when the latest version is.
func TestDeletePrefixLockOfTheRefusedVersion(t *testing.T) {
	s, f := fakeStore(t)
	o := recordings.Object{Key: uuid.NewString() + "/s/a"}
	f.Unversioned = true
	putObject(t, s, o.Key, "null")
	f.Unversioned = false
	putObject(t, s, o.Key, "latest")
	require.NoError(t, s.LegalHold(t.Context(), o, true))
	latest := f.Find(o.Key, "").ID
	f.Intercept = answer("delete", "<DeleteResult><Error><Key>"+o.Key+"</Key><Code>InternalError</Code></Error>"+
		"<Error><Key>"+o.Key+"</Key><VersionId>"+latest+"</VersionId><Code>AccessDenied</Code></Error></DeleteResult>")
	_, locked, err := s.DeletePrefix(t.Context(), strings.TrimSuffix(o.Key, "s/a"))
	require.ErrorContains(t, err, "InternalError")
	assert.Equal(t, 1, locked)
}

// TestDeletePrefixLockExcusesItsVersionOnly: what stays beside a locked version
// is still an error.
func TestDeletePrefixLockExcusesItsVersionOnly(t *testing.T) {
	s, f := fakeStore(t)
	prefix := uuid.NewString() + "/"
	held := recordings.Object{Key: prefix + "held"}
	putObject(t, s, held.Key, "h")
	putObject(t, s, prefix+"stays", "s")
	require.NoError(t, s.LegalHold(t.Context(), held, true))
	f.Intercept = answer("delete", "<DeleteResult><Error><Key>"+held.Key+"</Key><VersionId>1</VersionId><Code>AccessDenied</Code></Error>"+
		"<Deleted><Key>"+prefix+"stays</Key><VersionId>2</VersionId></Deleted></DeleteResult>")
	_, locked, err := s.DeletePrefix(t.Context(), prefix)
	require.ErrorContains(t, err, "1 objects are still there")
	assert.Equal(t, 1, locked)
}

// TestDeletePrefixForeignVersionForNull: another version id does not stand for "null".
func TestDeletePrefixForeignVersionForNull(t *testing.T) {
	s, f := fakeStore(t)
	f.Unversioned = true
	prefix := uuid.NewString() + "/"
	putObject(t, s, prefix+"a", "x")
	f.Intercept = answer("delete", "<DeleteResult><Deleted><Key>"+prefix+"a</Key><VersionId>9</VersionId></Deleted></DeleteResult>")
	deleted, _, err := s.DeletePrefix(t.Context(), prefix)
	require.ErrorContains(t, err, "not confirmed")
	assert.Zero(t, deleted)
}
