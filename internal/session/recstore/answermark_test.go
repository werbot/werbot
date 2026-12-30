package recstore_test

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

const notS3 = "not an S3 answer"

// page is what a proxy or a parked domain shows; it names every document of S3.
const page = "<!DOCTYPE html>\n<html><body>We will be back soon <DeleteResult></DeleteResult>" +
	"<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration></body></html>"

// bucketCalls are the requests of s by their operation of S3, for an object that
// need not be there.
func bucketCalls(t *testing.T, s *recstore.S3) map[string]func() error {
	org, sess := uuid.New(), uuid.New()
	o := recordings.Object{Key: s.Key(org, sess, 0), Version: "1"}
	return map[string]func() error{
		"PutObject": func() error { _, err := s.Put(t.Context(), org, sess, 0, []byte("x")); return err },
		"GetObject": func() error {
			rc, err := s.Get(t.Context(), org, sess, 0, "")
			if err == nil {
				_ = rc.Close()
			}
			return err
		},
		"DeleteObjects":              func() error { return s.Delete(t.Context(), org, sess, []recordings.Object{o}) },
		"DeleteObject":               func() error { return s.DeleteObject(t.Context(), "o") },
		"ListObjectVersions":         func() error { _, _, err := s.DeletePrefix(t.Context(), org.String()+"/"); return err },
		"GetObjectLockConfiguration": func() error { _, err := s.LockConfig(t.Context()); return err },
		"PutObjectRetention": func() error {
			return s.Retain(t.Context(), o, recordings.ModeGovernance, time.Now().Add(time.Hour))
		},
		"PutObjectLegalHold": func() error { return s.LegalHold(t.Context(), o, true) },
		"GetObjectLegalHold": func() error { _, err := s.LegalHoldOf(t.Context(), o); return err },
	}
}

// TestOwnBucketForeignAnswers: a whole 2xx answer that S3 would not give to the
// request, as a proxy or a parked domain sends it, is a failed request with a code
// of its own, tried once: nothing counts as stored, deleted, locked or without a
// lock. An answer without a body to a request that has none in S3 either cannot be
// told from a real one.
func TestOwnBucketForeignAnswers(t *testing.T) {
	bodiless := []string{"DeleteObject", "PutObjectRetention", "PutObjectLegalHold"}
	for name, c := range map[string]struct {
		status     int
		etag, body string
		taken      []string // for a success
	}{
		"page":           {status: http.StatusOK, body: page},
		"page with etag": {status: http.StatusOK, etag: `W/"1"`, body: page, taken: []string{"GetObject"}},
		"text":           {status: http.StatusOK, body: "soon <DeleteResult></DeleteResult>"},
		"json":           {status: http.StatusOK, body: `{"DeleteResult": "<DeleteResult/>"}`},
		"empty":          {status: http.StatusOK, taken: bodiless},
		"no content":     {status: http.StatusNoContent, taken: bodiless},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakes3.New(t)
			f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Content-Type", "text/html")
				if c.etag != "" {
					w.Header().Set("ETag", c.etag)
				}
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
				return true
			}
			for operation, call := range bucketCalls(t, bucketAt(t, f.URL, &http.Client{}, io.Discard)) {
				before := len(f.Lines())
				err := call()
				assert.Len(t, f.Lines(), before+1, operation)
				if slices.Contains(c.taken, operation) {
					assert.NoError(t, err, operation)
				} else if assert.Error(t, err, operation) {
					assert.Equal(t, notS3, errorCodeOf(t, err), operation)
					assert.NotErrorIs(t, err, recordings.ErrLockUnsupported, operation)
				}
			}
		})
	}
}

// TestOwnBucketForeignLater: the same for the requests that follow another one: a
// bucket that goes away in the middle ends an upload and a deletion with an error.
func TestOwnBucketForeignLater(t *testing.T) {
	upload := func(s *recstore.S3, size int) error {
		recstore.SetParts(s, 4, 2)
		_, err := s.PutObject(t.Context(), "o", strings.NewReader(strings.Repeat("x", size)))
		return err
	}
	deletion := func(s *recstore.S3) error {
		_, _, err := s.DeletePrefix(t.Context(), uuid.NewString()+"/")
		return err
	}
	for name, c := range map[string]struct {
		method, param, body string
		call                func(s *recstore.S3) error
	}{
		"CreateMultipartUpload":   {http.MethodPost, "uploads", page, func(s *recstore.S3) error { return upload(s, 6) }},
		"UploadPart":              {http.MethodPut, "partNumber", "", func(s *recstore.S3) error { return upload(s, 6) }},
		"CompleteMultipartUpload": {http.MethodPost, "uploadId", page, func(s *recstore.S3) error { return upload(s, 6) }},
		"AbortMultipartUpload":    {http.MethodDelete, "uploadId", page, func(s *recstore.S3) error { return upload(s, 9) }},
		"ListObjectsV2":           {http.MethodGet, "list-type", page, deletion},
		"GetBucketVersioning":     {http.MethodGet, "versioning", page, deletion},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakes3.New(t)
			f.NoVersions, f.Unversioned = true, true
			s := bucketAt(t, f.URL, &http.Client{}, io.Discard)
			require.NoError(t, upload(s, 6), "control")
			require.NoError(t, deletion(s), "control")
			f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != c.method || !r.URL.Query().Has(c.param) {
					return false
				}
				_, _ = io.WriteString(w, c.body)
				return true
			}
			require.ErrorContains(t, c.call(s), notS3)
		})
	}
}

// TestOwnBucketRootElement: the document of an answer is known by its root
// element, however S3 or a clone of it writes that, and not without its end.
func TestOwnBucketRootElement(t *testing.T) {
	const ns = `xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`
	for name, c := range map[string]struct {
		body string
		good bool
	}{
		"plain":       {"<DeleteResult></DeleteResult>", true},
		"empty":       {"<DeleteResult/>", true},
		"declaration": {`<?xml version="1.0" encoding="UTF-8"?>` + "\n<DeleteResult " + ns + "></DeleteResult>\n", true},
		"prefix":      {`<s3:DeleteResult xmlns:s3="http://s3.amazonaws.com/doc/2006-03-01/"></s3:DeleteResult>`, true},
		"comment":     {"\n <!-- <html> -->\n <DeleteResult></DeleteResult>", true},
		"mark":        {"\ufeff<DeleteResult></DeleteResult>", true},
		"only named":  {"<!-- <DeleteResult> --><html></html>", false},
		"other case":  {"<deleteresult></deleteresult>", false},
		"longer name": {"<DeleteResults></DeleteResults>", false},
		"no end":      {"<DeleteResult>", false},
		"blank":       {" \n", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakes3.New(t)
			f.Intercept = answer("delete", c.body)
			err := bucketCalls(t, bucketAt(t, f.URL, &http.Client{}, io.Discard))["DeleteObjects"]()
			assert.Equal(t, c.good, err == nil, "%v", err)
		})
	}
}

// TestOwnBucketErrorDocument: S3 can send its error with status 200. It is the
// error of the request, with its own code.
func TestOwnBucketErrorDocument(t *testing.T) {
	f := fakes3.New(t)
	f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("ETag", `"1"`)
		_, _ = io.WriteString(w, "<Error><Code>InternalError</Code></Error>")
		return true
	}
	t.Run("operations", func(t *testing.T) {
		for operation, call := range bucketCalls(t, bucketAt(t, f.URL, &http.Client{}, io.Discard)) {
			if operation == "GetObject" {
				continue // with an ETag it is an object
			}
			t.Run(operation, func(t *testing.T) {
				t.Parallel() // each is tried again
				err := call()
				require.Error(t, err)
				assert.Equal(t, "InternalError", errorCodeOf(t, err))
			})
		}
	})
}

// useBucket sends every request that a store sends to s, whose bucket has Object
// Lock, and expects each to succeed.
func useBucket(t *testing.T, s *recstore.S3) {
	t.Helper()
	ctx, org, sess := t.Context(), uuid.New(), uuid.New()
	objects := []recordings.Object{
		{Key: s.Key(org, sess, 0), Version: put(t, s, org, sess, 0, "a")},
		{Key: s.Key(org, sess, 1), Version: put(t, s, org, sess, 1, "b")},
	}
	_, err := s.PutManifest(ctx, org, sess, []byte("{}"))
	require.NoError(t, err)
	assert.Equal(t, "a", read(t, s, org, sess, 0))
	c, err := s.LockConfig(ctx)
	require.NoError(t, err)
	assert.True(t, c.Enabled)

	require.NoError(t, s.LegalHold(ctx, objects[0], true))
	require.NoError(t, s.Retain(ctx, objects[1], recordings.ModeGovernance, time.Now().Add(time.Minute)))
	require.ErrorIs(t, s.Delete(ctx, org, sess, objects), recstore.ErrRefused)
	deleted, locked, err := s.DeletePrefix(ctx, org.String()+"/")
	require.NoError(t, err)
	assert.Equal(t, [2]int{1, 2}, [2]int{deleted, locked}, "the manifest goes, what is held or retained stays")
	require.NoError(t, s.LegalHold(ctx, objects[0], false))
	require.NoError(t, s.Delete(ctx, org, sess, objects[:1]))

	recstore.SetParts(s, 5<<20, 2)
	big := org.String() + "/big"
	putObject(t, s, big, strings.Repeat("x", 6<<20))
	_, err = s.PutObject(ctx, big, strings.NewReader(strings.Repeat("x", 11<<20)))
	require.ErrorContains(t, err, "more than 2 parts")
	assert.NotContains(t, err.Error(), "abort")
	require.NoError(t, s.DeleteObject(ctx, big))
}

// TestOwnBucketRealAnswers is the control for the fake; TestS3LockOwnBucket is
// the one for a real store.
func TestOwnBucketRealAnswers(t *testing.T) {
	f := fakes3.New(t)
	f.LockXML = "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"
	useBucket(t, bucketAt(t, f.URL, &http.Client{}, io.Discard))

	f.NoVersions, f.Unversioned = true, true
	s, prefix := bucketAt(t, f.URL, &http.Client{}, io.Discard), uuid.NewString()+"/"
	putObject(t, s, prefix+"a", "x")
	deleted, _, err := s.DeletePrefix(t.Context(), prefix) // by the versioning of the bucket and the listing of objects
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
}
