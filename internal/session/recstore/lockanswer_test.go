package recstore_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestInstallationBucketForeignLockAnswers: in the installation's bucket too, a page that a
// proxy sends with status 200 sets no retention and turns no legal hold on or off. It does
// not prove either that nothing changed. An answer without a body is the success of S3, and
// the recording itself does not depend on what an unusual store writes in its answer.
//
// Each answer has its own bucket and they are asked together, because the client waits some
// seconds between its repetitions.
func TestInstallationBucketForeignLockAnswers(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		code   string // "" is a success
	}{
		"page":           {http.StatusOK, page, notS3},
		"long page":      {http.StatusOK, page + strings.Repeat(" ", 1<<20), "request failed"},
		"text":           {http.StatusOK, "soon", notS3},
		"json":           {http.StatusOK, `{"status": "ok"}`, notS3},
		"accepted":       {http.StatusAccepted, page, notS3},
		"error document": {http.StatusOK, "<Error><Code>AccessDenied</Code></Error>", "AccessDenied"},
		"empty":          {http.StatusOK, "", ""},
		"no content":     {http.StatusNoContent, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := fakes3.New(t)
			f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
				return true
			}
			s, o := bucketAt(t, f.URL, nil, io.Discard), recordings.Object{Key: "k", Version: "1"}
			for call, do := range map[string]func() error{
				"retain": func() error {
					return s.Retain(t.Context(), o, recordings.ModeGovernance, time.Now().Add(time.Hour))
				},
				"on": func() error { return s.LegalHold(t.Context(), o, true) },
				"off": func() error {
					before := len(f.Lines())
					err := s.LegalHold(t.Context(), o, false)
					assert.Len(t, f.Lines(), before+1, "off is sent once")
					return err
				},
			} {
				err := do()
				if c.code == "" {
					require.NoError(t, err, call)
					continue
				}
				require.Error(t, err, call)
				assert.Equal(t, c.code, errorCodeOf(t, err), call)
				assert.NotErrorIs(t, err, recordings.ErrSentOnce, call)
			}
			_, err := s.Put(t.Context(), uuid.New(), uuid.New(), 0, []byte("x"))
			if name != "error document" {
				require.NoError(t, err, "the recording goes on")
			}
		})
	}
}
