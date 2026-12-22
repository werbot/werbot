package recstore_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestDeletePrefixGoesOnAfterRefusal: one version the store refuses to delete
// stays an error, and the pages after it still go; an answer of refusals only
// ends the call.
func TestDeletePrefixGoesOnAfterRefusal(t *testing.T) {
	s, f, a, b := pagedOrgs(t)
	first := recordings.Object{Key: a + "s/o0"}
	require.NoError(t, s.LegalHold(t.Context(), first, true))
	f.Intercept = func(w http.ResponseWriter, r *http.Request) bool { // the hold cannot be read
		return refuse("legal-hold", http.StatusForbidden, "AccessDenied")(w, r)
	}
	deleted, locked, err := s.DeletePrefix(t.Context(), a)
	require.ErrorContains(t, err, "AccessDenied")
	require.NotErrorIs(t, err, recstore.ErrUnfinished)
	assert.Equal(t, 4, deleted)
	assert.Zero(t, locked)
	assert.Equal(t, 1, f.Count(a))

	entry := func(o, version string) string {
		return "<Error><Key>" + b + "s/" + o + "</Key><VersionId>" + version + "</VersionId><Code>AccessDenied</Code></Error>"
	}
	before := deletionRequests(f.Lines())
	f.Intercept = answer("delete", "<DeleteResult>"+entry("o0", "6")+entry("o1", "7")+"</DeleteResult>")
	deleted, _, err = s.DeletePrefix(t.Context(), b)
	require.ErrorContains(t, err, "AccessDenied")
	assert.Zero(t, deleted)
	assert.Equal(t, 1, deletionRequests(f.Lines())-before)
	assert.Equal(t, 5, f.Count(b))
}

// TestDeletePrefixRefusalOutlivesTheTime: a call that found a fault and then ran
// out of time reports the fault.
func TestDeletePrefixRefusalOutlivesTheTime(t *testing.T) {
	s, f, a, _ := pagedOrgs(t)
	require.NoError(t, s.LegalHold(t.Context(), recordings.Object{Key: a + "s/o0"}, true))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unreadable := refuse("legal-hold", http.StatusForbidden, "AccessDenied")
	ended := fromListing(2, func(_ http.ResponseWriter, r *http.Request) bool { cancel(); <-r.Context().Done(); return true })
	f.Intercept = func(w http.ResponseWriter, r *http.Request) bool { return unreadable(w, r) || ended(w, r) }
	deleted, _, err := s.DeletePrefix(ctx, a)
	require.ErrorContains(t, err, "AccessDenied")
	require.NotErrorIs(t, err, recstore.ErrUnfinished)
	assert.Equal(t, 1, deleted)
}

// TestDeletePrefixEndsWhileReadingLocks: a refusal whose lock could not be read
// because the time was up is no fault of the store.
func TestDeletePrefixEndsWhileReadingLocks(t *testing.T) {
	s, f, a, _ := pagedOrgs(t)
	require.NoError(t, s.LegalHold(t.Context(), recordings.Object{Key: a + "s/o1"}, true))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !r.URL.Query().Has("retention") {
			return false
		}
		cancel()
		<-r.Context().Done()
		return true
	}
	deleted, locked, err := s.DeletePrefix(ctx, a)
	require.ErrorIs(t, err, recstore.ErrUnfinished)
	assert.Equal(t, 1, deleted)
	assert.Zero(t, locked)
}

// TestBucketLogsRefusals: a refusal of one object inside a 200 answer is logged
// with its code and message for the installation's bucket, once a request, and
// never for an own one; a version a lock keeps is no fault.
func TestBucketLogsRefusals(t *testing.T) {
	for name, hc := range map[string]*http.Client{"installation": nil, "own": {}} {
		t.Run(name, func(t *testing.T) {
			f := fakes3.New(t)
			var log bytes.Buffer
			s := bucketAt(t, f.URL, hc, &log)
			org, sess := uuid.New(), uuid.New()
			key := s.Key(org, sess, 0)
			putObject(t, s, key, "x")
			refusal := "<Error><Key>" + key + "</Key><VersionId>1</VersionId><Code>AccessDenied</Code><Message>no s3:DeleteObjectVersion\nforged</Message></Error>"
			f.Intercept = answer("delete", "<DeleteResult>"+refusal+refusal+"</DeleteResult>")
			for call, run := range map[string]func() error{
				"prefix":    func() error { _, _, err := s.DeletePrefix(t.Context(), org.String()+"/"); return err },
				"recording": func() error { return s.Delete(t.Context(), org, sess, []recordings.Object{{Key: key, Version: "1"}}) },
			} {
				log.Reset()
				err := run()
				require.ErrorContains(t, err, "AccessDenied", call)
				assert.NotContains(t, err.Error(), "no s3:", call)
				if hc != nil {
					assert.Empty(t, log.String(), call)
					continue
				}
				assert.Equal(t, 1, strings.Count(log.String(), "\n"), "one line: "+log.String())
				assert.Contains(t, log.String(), "code=AccessDenied", call)
				assert.Contains(t, log.String(), "no s3:DeleteObjectVersion", call)
				assert.NotContains(t, log.String(), org.String(), call)
			}

			f.Intercept = nil
			require.NoError(t, s.LegalHold(t.Context(), recordings.Object{Key: key}, true))
			log.Reset()
			_, locked, err := s.DeletePrefix(t.Context(), org.String()+"/")
			require.NoError(t, err)
			assert.Equal(t, 1, locked)
			assert.Empty(t, log.String(), "a lock")
		})
	}
}
