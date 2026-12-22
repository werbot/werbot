package orglife

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// TestSetStorageChecksBucket: an object of the organization is written, read and
// deleted in the bucket under the prefix, as those of a recording are and by its
// version, and its empty prefix is listed, then the settings are stored, with the secret under the key of the
// organization, audited and told to the replicas. B is untouched.
func TestSetStorageChecksBucket(t *testing.T) {
	r := newStoresRig(t)
	r.set(t, r.b, r.fake.settings())
	ofB := r.row(t, r.b.ID)
	seen := len(r.fake.lines())
	conn, err := r.sys.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(t.Context(), "LISTEN "+pgnotify.OrgStateChanged)
	require.NoError(t, err)

	in := r.fake.settings()
	in.Endpoint, in.Prefix = strings.ToUpper(in.Endpoint)+"/", "rec/"
	out := r.set(t, r.a, in)
	lines, requests := r.fake.lines()[seen:], r.fake.Requests()[seen:]
	require.Len(t, lines, 5)
	object := lines[0][len("PUT "):]
	assert.Regexp(t, "^/rec/"+r.a.ID.String()+`/[0-9a-f-]{36}/00000000\.gz$`, object)
	assert.Equal(t, []string{"PUT " + object, "GET " + object, "POST ", "GET ", "GET "}, lines)
	for i, listing := range []string{"versions", "list-type"} {
		query, err := url.ParseQuery(requests[3+i].Query)
		require.NoError(t, err)
		assert.True(t, query.Has(listing), listing)
		assert.Equal(t, strings.TrimSuffix(object[1:], "00000000.gz"), query.Get("prefix"), listing)
		assert.Equal(t, "10", query.Get("max-keys"), listing)
	}
	query, err := url.ParseQuery(requests[1].Query)
	require.NoError(t, err)
	require.NotEmpty(t, query.Get("versionId"))
	assert.Contains(t, string(requests[2].Body), "<VersionId>"+query.Get("versionId")+"</VersionId>")
	assert.Zero(t, r.fake.Count(""), "no version and no delete marker stays")
	assert.False(t, out.TestObjectLeft)
	assert.Zero(t, out.Left)

	in.Endpoint, in.Region = r.fake.url, "us-east-1"
	in.VerifiedAt, in.UpdatedAt = out.Settings.VerifiedAt, out.Settings.UpdatedAt
	assert.Equal(t, in, out.Settings)
	assert.WithinDuration(t, time.Now(), out.Settings.VerifiedAt, time.Minute)
	got, left, err := r.storage.Get(owner(t, r.a))
	require.NoError(t, err)
	assert.Equal(t, in, *got)
	assert.Zero(t, left)
	row, err := r.stores.settings(t.Context(), r.a.ID)
	require.NoError(t, err)
	assert.Regexp(t, "^org:[0-9a-f]{8}$", row.keyID)
	secret, err := r.stores.keys.Open(t.Context(), r.a.ID, row.secret, row.keyID)
	require.NoError(t, err)
	assert.Equal(t, testSecret, string(secret))
	_, err = r.stores.keys.Open(t.Context(), r.b.ID, row.secret, row.keyID)
	require.Error(t, err, "not with the key of B")

	assert.Equal(t, []string{fmt.Sprintf(`org_storage.set org_storage {"bucket": %q, "prefix": "rec/", "region": "us-east-1", "endpoint": %q}`,
		fakes3.Bucket, r.fake.url)}, r.events(t, r.a.ID))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	n, err := conn.Conn().WaitForNotification(ctx)
	require.NoError(t, err)
	assert.Equal(t, r.a.ID.String(), n.Payload)
	assert.Equal(t, ofB, r.row(t, r.b.ID))
	assert.Len(t, r.events(t, r.b.ID), 1)
}

// TestSetStorageCheckFails: a bucket that refuses, answers with something else or
// does not answer changes nothing; the answer has the request and the code. An
// object that was written is deleted also when it could not be read.
func TestSetStorageCheckFails(t *testing.T) {
	r := newStoresRig(t)
	r.set(t, r.a, r.fake.settings())
	r.stores.checkWait = 300 * time.Millisecond
	row, events := r.row(t, r.a.ID), r.events(t, r.a.ID)
	refuse := func(method, code string, status int) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, q *http.Request) bool {
			if q.Method != method {
				return false
			}
			fakes3.Error(w, status, code)
			return true
		}
	}
	all := []string{"PUT", "GET", "POST"}
	for name, tt := range map[string]struct {
		intercept func(http.ResponseWriter, *http.Request) bool
		want      string
		requests  []string
	}{
		"put":     {refuse(http.MethodPut, "AccessDenied", 403), "put: AccessDenied", []string{"PUT"}},
		"get":     {refuse(http.MethodGet, "AccessDenied", 403), "get: AccessDenied", all},
		"missing": {refuse(http.MethodGet, "NoSuchKey", 404), "get: NoSuchKey", all},
		"delete":  {refuse(http.MethodPost, "MethodNotAllowed", 405), "delete: MethodNotAllowed", all},
		"only put": {func(w http.ResponseWriter, q *http.Request) bool {
			if q.Method != http.MethodPut {
				fakes3.Error(w, 403, "No"+q.Method)
			}
			return q.Method != http.MethodPut
		}, "get: NoGET", all},
		"content": {func(w http.ResponseWriter, q *http.Request) bool {
			if q.Method == http.MethodGet {
				w.Header().Set("ETag", `"1"`)
				_, _ = w.Write([]byte("something else"))
			}
			return q.Method == http.MethodGet
		}, "get: content mismatch", all},
		"page": {func(w http.ResponseWriter, _ *http.Request) bool {
			_, _ = w.Write([]byte("<html><body>We will be back soon</body></html>"))
			return true
		}, "put: not an S3 answer", []string{"PUT"}},
		"silence": {func(_ http.ResponseWriter, q *http.Request) bool {
			<-q.Context().Done()
			return true
		}, "put: timeout", []string{"PUT"}},
	} {
		next := newOwnFake(t)
		next.Intercept = tt.intercept
		started := time.Now()
		_, err := r.storage.Set(owner(t, r.a), next.settings(), testSecret)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.Less(t, time.Since(started), 10*time.Second, name)
		assert.EqualError(t, err, "storage check failed: "+tt.want, name)
		assert.Equal(t, tt.requests, next.methods(), name)
	}
	for method, want := range map[string][]string{http.MethodPut: {"PUT"}, http.MethodGet: all} {
		ctx, cancel := context.WithCancel(owner(t, r.a))
		next := newOwnFake(t)
		next.Intercept = func(_ http.ResponseWriter, q *http.Request) bool {
			if q.Method == method {
				cancel()
			}
			return false
		}
		_, err := r.storage.Set(ctx, next.settings(), testSecret)
		require.ErrorIs(t, err, context.Canceled, "a caller that left learns nothing about the bucket")
		assert.Equal(t, want, next.methods(), method)
	}
	assert.Equal(t, row, r.row(t, r.a.ID))
	assert.Equal(t, events, r.events(t, r.a.ID))
}

// TestSetStorageValidation: a wrong field is named and no request is sent.
func TestSetStorageValidation(t *testing.T) {
	r := newStoresRig(t)
	for field, tt := range map[string]struct {
		set func(*StorageSettings, string)
		bad []string
	}{
		"endpoint": {func(s *StorageSettings, v string) { s.Endpoint = v }, []string{"", "https://", "s3.example.test", "http://s3.example.test",
			"https://s3.example.test/x", "https://s3.example.test//", "https://s3.example.test?x=1", "https://s3.example.test?", "https://s3.example.test#x",
			"https://key:secret@s3.example.test", "https://s3.example.test:port", "https://s3 example.test", "https://" + strings.Repeat("a", 250) + ".test"}},
		"bucket": {func(s *StorageSettings, v string) { s.Bucket = v }, []string{"", "ab", "Upper", "a/b", "-abc", "abc\n", strings.Repeat("a", 64)}},
		"prefix": {func(s *StorageSettings, v string) { s.Prefix = v }, []string{"a", "/", "/a/", "../", "a/../b/", "a//b/", "./", "a/./b/", "a b/",
			strings.Repeat("a", 256) + "/"}},
		"region":            {func(s *StorageSettings, v string) { s.Region = v }, []string{"a b", "a/b", strings.Repeat("a", 65)}},
		"access_key":        {func(s *StorageSettings, v string) { s.AccessKey = v }, []string{"", "a b", "a\nb", strings.Repeat("a", 129)}},
		"secret_access_key": {func(*StorageSettings, string) {}, []string{""}},
	} {
		for _, v := range tt.bad {
			in, secret := r.fake.settings(), testSecret
			tt.set(&in, v)
			if field == "secret_access_key" {
				secret = v
			}
			_, err := r.storage.Set(owner(t, r.a), in, secret)
			require.ErrorIs(t, err, apperr.ErrInvalidArgument, "%s %q", field, v)
			assert.True(t, strings.HasPrefix(err.Error(), field+": "), "%s %q: %s", field, v, err)
		}
	}
	assert.Empty(t, r.fake.lines())
	assert.Empty(t, r.row(t, r.a.ID))
	in := r.fake.settings()
	in.Prefix, in.Region = "it's/a.b/(c)_!*-1/", "eu-1"
	assert.Equal(t, in.Prefix, r.set(t, r.a, in).Settings.Prefix, "control")
}

// TestEndpointSpelling: an address has one spelling, since it is a part of the
// place of a recording. Another one is brought to it or refused.
func TestEndpointSpelling(t *testing.T) {
	for raw, want := range map[string]string{
		"HTTPS://S3.Example.test:443/":    "https://s3.example.test",
		"https://s3.example.test:8443":    "https://s3.example.test:8443",
		"https://xn--bcher-kva.test":      "https://xn--bcher-kva.test",
		"https://\u212a.example.test":     "https://k.example.test", // the Kelvin sign
		"https://192.0.2.1:8443":          "https://192.0.2.1:8443",
		"https://[::1]:443":               "https://[::1]",
		"https://[2001:DB8:0:0::0001]":    "https://[2001:db8::1]",
		"https://[2001:db8:0::1]:8443":    "https://[2001:db8::1]:8443",
		"https://[::ffff:192.0.2.1]":      "https://192.0.2.1",
		"https://[::ffff:c000:201]:8443/": "https://192.0.2.1:8443",
	} {
		got, ok := endpoint(raw)
		assert.True(t, ok, raw)
		assert.Equal(t, want, got)
	}
	for _, raw := range []string{
		"https://s3.example.test:", "https://s3.example.test:08443", "https://s3.example.test:0443", "https://s3.example.test:0",
		"https://s3.example.test:65536", "https://s3.example.test:443:443", "https://[2001:db8::1]:",
		"https://s3.example.test.", "https://s3.example.test.:8443", "https://s3..example.test", "https://.s3.example.test",
		"https://s3%2eexample.test", "https://b%C3%BCcher.test", "https://b\u00fccher.test", "https://s3\uff0eexample.test",
		"https://3221225985", "https://192.0.513", "https://192.0.2.001", "https://0xc0.0.2.1", "https://192.0.2.0x1", // 192.0.2.1 for the resolver of the system
		"https://[2001:db8::1%25en0]", "https://key@s3.example.test", "https://s3.example.test/x",
	} {
		got, ok := endpoint(raw)
		assert.False(t, ok, "%s is %s", raw, got)
	}
}

// TestOwnStorageBlocksPrivateAddresses: the client of the server sends nothing to
// an address inside the network, whatever the settings say.
func TestOwnStorageBlocksPrivateAddresses(t *testing.T) {
	r := newStoresRig(t)
	r.set(t, r.b, r.fake.settings())
	seen := len(r.fake.lines())
	require.NotZero(t, seen, "control: the test client reaches the fake")
	r.stores.ownHTTP = safehttp.NewStreamClient(5 * time.Second)
	for _, url := range []string{r.fake.url, strings.Replace(r.fake.url, "127.0.0.1", "localhost", 1), "https://169.254.169.254", "https://[::1]:443", "https://10.0.0.1"} {
		in := r.fake.settings()
		in.Endpoint = url
		_, err := r.storage.Set(owner(t, r.a), in, testSecret)
		require.EqualError(t, err, "storage check failed: put: address not allowed", url)
	}
	assert.Len(t, r.fake.lines(), seen)
	assert.Empty(t, r.row(t, r.a.ID))

	// settings from elsewhere, a restored backup for example
	r.exec(t, "UPDATE org_storage SET updated_at = now() + interval '1 s' WHERE org_id = $1", r.b.ID)
	s, err := r.stores.For(t.Context(), r.b.ID, r.fake.settings().place(), 1)
	require.NoError(t, err)
	_, err = s.Put(t.Context(), r.b.ID, uuid.New(), 0, []byte("x"))
	require.ErrorContains(t, err, "address not allowed")
	assert.Len(t, r.fake.lines(), seen)
}
