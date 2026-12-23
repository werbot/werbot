package recstore_test

import (
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

const (
	answerLimit = 64 << 10
	pageLimit   = 4 << 20
	// floodSize stands for an endless answer: a client without a limit reads all of it.
	floodSize = 4 * pageLimit
)

// flood answers every request with head and then the letter fill up to floodSize.
type flood struct {
	status  int
	head    func(r *http.Request) string
	fill    byte
	answers []*floodBody
}

type floodBody struct {
	io.Reader
	read   int
	closed bool
}

func (b *floodBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += n
	return n, err
}

func (b *floodBody) Close() error { b.closed = true; return nil }

// letters is one letter without an end.
type letters byte

func (l letters) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(l)
	}
	return len(p), nil
}

func (f *flood) RoundTrip(r *http.Request) (*http.Response, error) {
	b := &floodBody{Reader: io.LimitReader(io.MultiReader(strings.NewReader(f.head(r)), letters(f.fill)), floodSize)}
	f.answers = append(f.answers, b)
	return &http.Response{StatusCode: f.status, Header: http.Header{"X-Amz-Version-Id": {"v1"}, "Etag": {`"1"`}}, Body: b, Request: r}, nil
}

// text is the same head for every request.
func text(s string) func(*http.Request) string { return func(*http.Request) string { return s } }

// goodAnswer is a whole answer that says what a caller could take for success.
func goodAnswer(r *http.Request) string {
	for param, doc := range map[string]string{
		"object-lock": "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>",
		"versions":    "<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>",
		"delete":      "<DeleteResult></DeleteResult>",
		"versioning":  "<VersioningConfiguration></VersioningConfiguration>",
		"list-type":   "<ListBucketResult><IsTruncated>false</IsTruncated><KeyCount>0</KeyCount></ListBucketResult>",
	} {
		if r.URL.Query().Has(param) {
			return doc
		}
	}
	return ""
}

// TestOwnBucketAnswerLimit: the client of an own bucket reads at most 64 KiB of
// an answer, a little more of a deletion of one object or of a listing that was
// asked for few, 4 MiB of any other listing, and closes it. A longer one is an
// error of every request, whatever its beginning or its status says: nothing is
// stored, deleted, locked, missing or empty. No name of an object makes the answer
// one of GetObject.
func TestOwnBucketAnswerLimit(t *testing.T) {
	org, sess := uuid.New(), uuid.New()
	object := recordings.Object{Key: "k?x-id=GetObject", Version: "v&x-id=GetObject"}
	longer := map[string]int{ // when they succeed
		"DeletePrefix": pageLimit,            // stops at its first listing
		"DeletePages":  answerLimit + 40<<10, // of 10 entries, as the check of a bucket
		"Delete":       answerLimit + 4<<10,  // of one object, as the check of a bucket
	}
	for name, f := range map[string]flood{
		"200 good":  {status: http.StatusOK, head: goodAnswer, fill: ' '},
		"200 blank": {status: http.StatusOK, head: text(""), fill: ' '},
		"200 text":  {status: http.StatusOK, head: text("<R><Key>"), fill: 'a'},
		"404":       {status: http.StatusNotFound, head: text("<Error><Code>NoSuchKey</Code><Message>"), fill: 'a'},
		"500":       {status: http.StatusInternalServerError, head: text("<Error><Code>InternalError</Code><Message>"), fill: 'a'},
		"501":       {status: http.StatusNotImplemented, head: text("<Error><Code>NotImplemented</Code><Message>"), fill: 'a'},
	} {
		t.Run(name, func(t *testing.T) {
			s := bucketAt(t, "http://bucket.example.test", &http.Client{Transport: &f}, io.Discard)
			calls := map[string]func() error{
				"Put": func() error {
					v, err := s.Put(t.Context(), org, sess, 0, []byte("x"))
					assert.Empty(t, v)
					return err
				},
				"PutObject":    func() error { _, err := s.PutObject(t.Context(), object.Key, strings.NewReader("x")); return err },
				"Delete":       func() error { return s.Delete(t.Context(), org, sess, []recordings.Object{{Key: s.Key(org, sess, 0)}}) },
				"DeleteObject": func() error { return s.DeleteObject(t.Context(), object.Key) },
				"DeletePrefix": func() error {
					deleted, locked, err := s.DeletePrefix(t.Context(), org.String()+"/")
					assert.Zero(t, deleted+locked)
					return err
				},
				"DeletePages": func() error {
					deleted, locked, err := s.DeletePages(t.Context(), org.String()+"/", 10)
					assert.Zero(t, deleted+locked)
					return err
				},
				"LockConfig": func() error {
					c, err := s.LockConfig(t.Context())
					assert.Equal(t, recordings.LockConfig{}, c)
					return err
				},
				"Retain": func() error {
					return s.Retain(t.Context(), object, recordings.ModeGovernance, time.Now().Add(time.Hour))
				},
				"LegalHold": func() error { return s.LegalHold(t.Context(), object, true) },
				"LegalHoldOf": func() error {
					on, err := s.LegalHoldOf(t.Context(), object)
					assert.False(t, on)
					return err
				},
			}
			if f.status != http.StatusOK {
				calls["Get"] = func() error { _, err := s.Get(t.Context(), org, sess, 0, ""); return err }
			}
			for call, run := range calls {
				f.answers = nil
				limit := answerLimit
				if f.status == http.StatusOK {
					limit = max(limit, longer[call])
				}
				err := run()
				if assert.Error(t, err, call) {
					assert.Equal(t, "request failed", errorCodeOf(t, err), call)
					assert.NotErrorIs(t, err, fs.ErrNotExist, call)
					assert.NotErrorIs(t, err, recordings.ErrLockUnsupported, call)
				}
				assert.Len(t, f.answers, 1, "%s: the next answer is as long", call)
				for _, a := range f.answers {
					assert.LessOrEqual(t, a.read, limit+1, call)
					assert.True(t, a.closed, call)
				}
			}
		})
	}
}

// TestOwnBucketLongestPage: 1000 versions with the longest keys that a prefix of
// 256 characters and the layout of the keys allow, each character of the prefix
// escaped, and version ids of 1024 bytes, the most of S3, are listed and deleted.
func TestOwnBucketLongestPage(t *testing.T) {
	f := fakes3.New(t)
	org, base := uuid.New(), strings.Repeat("'", 255)+"/"
	var page, deleted strings.Builder
	for i := range 1000 {
		key := strings.ReplaceAll(base, "'", "&apos;") + session.ManifestKey(org, uuid.New())
		entry := fmt.Sprintf("<Key>%s</Key><VersionId>%01024d</VersionId>", key, i)
		fmt.Fprintf(&page, "<Version>%s<IsLatest>true</IsLatest><LastModified>2026-12-22T00:00:00.000Z</LastModified><ETag>&quot;%032d&quot;</ETag>"+
			"<ChecksumAlgorithm>CRC64NVME</ChecksumAlgorithm><ChecksumType>FULL_OBJECT</ChecksumType><Size>131072</Size><StorageClass>INTELLIGENT_TIERING</StorageClass>"+
			"<Owner><ID>%064d</ID><DisplayName>%064d</DisplayName></Owner></Version>", entry, i, i, i)
		fmt.Fprintf(&deleted, "<Deleted>%s</Deleted>", entry)
	}
	assert.Greater(t, page.Len(), 3<<20, "a page near the limit")
	f.Intercept = replay("", page.String(), deleted.String(), "")
	n, locked, err := bucketAt(t, f.URL, &http.Client{}, io.Discard).WithPrefix(base).DeletePrefix(t.Context(), org.String()+"/")
	require.NoError(t, err)
	assert.Equal(t, [2]int{1000, 0}, [2]int{n, locked})
}

// TestOwnBucketAllRefused: the answer to a deletion of 1000 objects, each of them
// refused, is read whole for the longest keys and versions, each character of the
// prefix escaped, and for the shortest, whose entries grow most against the
// request. An endless answer to the same request ends at 4 MiB.
func TestOwnBucketAllRefused(t *testing.T) {
	org, sess := uuid.New(), uuid.New()
	for name, c := range map[string]struct{ base, version string }{
		"longest":  {strings.Repeat("'", 255) + "/", strings.Repeat("v", 1024)},
		"shortest": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakes3.New(t)
			s := bucketAt(t, f.URL, &http.Client{}, io.Discard).WithPrefix(c.base)
			objects := chunks(s, org, sess, 1000)
			var refused strings.Builder
			for i := range objects {
				objects[i].Version = c.version
				fmt.Fprintf(&refused, "<Error><Key>%s</Key><VersionId>%s</VersionId><Code>AccessDenied</Code><Message>%0300d</Message></Error>",
					strings.ReplaceAll(objects[i].Key, "'", "&apos;"), c.version, i)
			}
			f.Intercept = answer("delete", "<DeleteResult>"+refused.String()+"</DeleteResult>")
			err := s.Delete(t.Context(), org, sess, objects)
			require.ErrorIs(t, err, recstore.ErrRefused)
			assert.Equal(t, "AccessDenied", errorCodeOf(t, err))

			endless := &flood{status: http.StatusOK, head: goodAnswer, fill: ' '}
			s = bucketAt(t, "http://bucket.example.test", &http.Client{Transport: endless}, io.Discard).WithPrefix(c.base)
			require.Error(t, s.Delete(t.Context(), org, sess, objects))
			assert.LessOrEqual(t, endless.answers[0].read, pageLimit+1)
		})
	}
}

// TestOwnBucketObjectWhole: the limit of the answers is not one of the size of
// an object, whose reader has its own; closing it closes the answer.
func TestOwnBucketObjectWhole(t *testing.T) {
	f := &flood{status: http.StatusOK, head: text("begin"), fill: 'a'}
	s := bucketAt(t, "http://bucket.example.test", &http.Client{Transport: f}, io.Discard)
	rc, err := s.GetObject(t.Context(), "o")
	require.NoError(t, err)
	assert.Zero(t, f.answers[0].read, "the reader decides how much")
	n, err := io.Copy(io.Discard, rc)
	require.NoError(t, err)
	assert.EqualValues(t, floodSize, n)
	assert.False(t, f.answers[0].closed)
	require.NoError(t, rc.Close())
	assert.True(t, f.answers[0].closed)
}
