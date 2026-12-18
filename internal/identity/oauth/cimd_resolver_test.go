package oauth_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestCIMDResolveAndCache: the TTL comes from Cache-Control max-age or
// Expires - Date, within 5 minutes and 24 hours; a cached document is not
// fetched again until it expires.
func TestCIMDResolveAndCache(t *testing.T) {
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	ctx := context.Background()
	date := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		headers http.Header
		want    time.Duration
	}{
		"max-age under the floor": {http.Header{"Cache-Control": {"public, max-age=60"}}, 5 * time.Minute},
		"max-age in range":        {http.Header{"Cache-Control": {"max-age=3600"}}, time.Hour},
		"max-age over the cap":    {http.Header{"Cache-Control": {"max-age=172800"}}, 24 * time.Hour},
		"no headers":              {nil, 5 * time.Minute},
		"no-store":                {http.Header{"Cache-Control": {"no-store, max-age=3600"}}, 5 * time.Minute},
		"no-cache":                {http.Header{"Cache-Control": {"no-cache"}}, 5 * time.Minute},
		"expires minus date": {http.Header{
			"Date": {date.Format(http.TimeFormat)}, "Expires": {date.Add(2 * time.Hour).Format(http.TimeFormat)},
		}, 2 * time.Hour},
		"expires over the cap": {http.Header{
			"Date": {date.Format(http.TimeFormat)}, "Expires": {date.Add(48 * time.Hour).Format(http.TimeFormat)},
		}, 24 * time.Hour},
		"bad expires": {http.Header{"Date": {date.Format(http.TimeFormat)}, "Expires": {"0"}}, 5 * time.Minute},
	} {
		doc := cimdServer(t, validDoc, c.headers)
		r := doc.resolver(app)
		md, err := r.Resolve(ctx, doc.clientID)
		require.NoError(t, err, name)
		assert.Equal(t, doc.clientID, md.ClientID, name)
		row := readMetadataRow(t, pool, doc.clientID)
		assert.True(t, row.HasDoc, name)
		assert.Nil(t, row.Error, name)
		assert.InDelta(t, c.want.Seconds(), row.Expires.Seconds(), 5, name)

		_, err = r.Resolve(ctx, doc.clientID)
		require.NoError(t, err, name)
		assert.EqualValues(t, 1, doc.hits.Load(), name+": cached")
	}

	doc := cimdServer(t, validDoc, nil)
	r := doc.resolver(app)
	_, err := r.Resolve(ctx, doc.clientID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE oauth_client_metadata SET expires_at = now() - interval '1 second' WHERE client_id = $1", doc.clientID)
	require.NoError(t, err)
	_, err = r.Resolve(ctx, doc.clientID)
	require.NoError(t, err)
	assert.EqualValues(t, 2, doc.hits.Load(), "expired: fetched again")
}

// TestCIMDResolveCLI: werbot-cli is the static client; any other non-URL id is unknown.
func TestCIMDResolveCLI(t *testing.T) {
	pool, _ := dbtest.New(t)
	r := oauth.NewCIMDResolver(pool, http.DefaultClient, nil)
	md, err := r.Resolve(context.Background(), oauth.ClientCLI)
	require.NoError(t, err)
	assert.Equal(t, oauth.ClientCLI, md.ClientID)
	assert.Equal(t, oauth.ClientKindCLI, md.Kind)
	for _, id := range []string{"x", "http://client.example/c", "https://client.example/"} {
		_, err = r.Resolve(context.Background(), id)
		assert.ErrorIs(t, err, apperr.ErrNotFound, id)
	}
}

// TestCIMDNoRedirects: a redirect is an error and its Location is never
// requested, even with a client that would follow it.
func TestCIMDNoRedirects(t *testing.T) {
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	var second atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		_, _ = w.Write(cimdDoc("https://"+r.Host+"/c.json", nil))
	}))
	defer target.Close()
	doc := cimdServer(t, validDoc, http.Header{"Location": {target.URL + "/c.json"}})
	doc.answer(http.StatusFound, nil)

	follows := doc.Client() // default CheckRedirect: follows up to 10 redirects
	r := oauth.NewCIMDResolver(app, follows, nil)
	_, err := r.Resolve(context.Background(), doc.clientID)
	require.Error(t, err)
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.Zero(t, second.Load(), "the redirect was followed")
	assert.False(t, readMetadataRow(t, pool, doc.clientID).HasDoc)
}

// TestCIMDRejects: a non-200 answer, a body over 16 KiB or an invalid
// document is an error; the row records it (document NULL, error set,
// expired) and the next Resolve fetches again.
func TestCIMDRejects(t *testing.T) {
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	ctx := context.Background()
	big := func(id string) []byte {
		b := cimdDoc(id, map[string]any{"client_name": "x"})
		return append(b, bytes.Repeat([]byte(" "), oauth.CIMDMaxBytes+1-len(b))...)
	}
	for name, c := range map[string]struct {
		status int
		body   func(string) []byte
	}{
		"404":          {http.StatusNotFound, validDoc},
		"500":          {http.StatusInternalServerError, validDoc},
		"204":          {http.StatusNoContent, func(string) []byte { return nil }},
		"203 document": {http.StatusNonAuthoritativeInfo, validDoc},
		"304 document": {http.StatusNotModified, validDoc},
		"16385 bytes":  {http.StatusOK, big},
		"not json":     {http.StatusOK, func(string) []byte { return []byte("<html>secret-marker</html>") }},
		"bad document": {http.StatusOK, func(id string) []byte { return cimdDoc(id, map[string]any{"client_secret": "s"}) }},
	} {
		doc := cimdServer(t, validDoc, nil)
		doc.answer(c.status, c.body(doc.clientID))
		r := doc.resolver(app)
		_, err := r.Resolve(ctx, doc.clientID)
		require.Error(t, err, name)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		if strings.Contains(err.Error(), "secret-marker") {
			t.Fatal("resolve error repeats the body")
		}
		row := readMetadataRow(t, pool, doc.clientID)
		assert.False(t, row.HasDoc, name)
		require.NotNil(t, row.Error, name)
		assert.NotEmpty(t, *row.Error, name)
		assert.LessOrEqual(t, row.Expires, time.Duration(0), name+": not cached")

		_, err = r.Resolve(ctx, doc.clientID)
		require.Error(t, err, name)
		assert.EqualValues(t, 2, doc.hits.Load(), name+": fetched again")
	}

	// A body of exactly 16 KiB is read whole.
	doc := cimdServer(t, func(id string) []byte {
		b := cimdDoc(id, nil)
		return append(b, bytes.Repeat([]byte(" "), oauth.CIMDMaxBytes-len(b))...)
	}, nil)
	_, err := doc.resolver(app).Resolve(ctx, doc.clientID)
	require.NoError(t, err)

	// A failure after an expired good document drops it; a later success caches again.
	doc = cimdServer(t, validDoc, nil)
	r := doc.resolver(app)
	_, err = r.Resolve(ctx, doc.clientID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE oauth_client_metadata SET expires_at = now() WHERE client_id = $1", doc.clientID)
	require.NoError(t, err)
	doc.answer(http.StatusNotFound, nil)
	_, err = r.Resolve(ctx, doc.clientID)
	require.Error(t, err)
	assert.False(t, readMetadataRow(t, pool, doc.clientID).HasDoc)
	doc.answer(http.StatusOK, validDoc(doc.clientID))
	_, err = r.Resolve(ctx, doc.clientID)
	require.NoError(t, err)
	row := readMetadataRow(t, pool, doc.clientID)
	assert.True(t, row.HasDoc)
	assert.Nil(t, row.Error)
}

func TestCIMDAllowedDomains(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	org := uuid.New()
	allow := func(domains ...string) oauth.ClientResolver {
		return oauth.NewCIMDResolver(pool, http.DefaultClient, func(_ context.Context, id uuid.UUID) ([]string, error) {
			require.Equal(t, org, id)
			return domains, nil
		})
	}
	require.NoError(t, allow().Allowed(ctx, org, "https://anything.example/c"))
	require.NoError(t, oauth.NewCIMDResolver(pool, http.DefaultClient, nil).Allowed(ctx, org, "https://anything.example/c"))
	r := allow("example.com")
	require.NoError(t, r.Allowed(ctx, org, "https://client.example.com/c.json"))
	require.NoError(t, r.Allowed(ctx, org, "https://example.com/c.json"))
	require.NoError(t, r.Allowed(ctx, org, "https://EXAMPLE.com:8443/c.json"))
	require.NoError(t, r.Allowed(ctx, org, oauth.ClientCLI))
	for _, id := range []string{"https://evilexample.com/c", "https://example.com.evil.net/c", "https://other.example/c"} {
		err := r.Allowed(ctx, org, id)
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, id)
		assert.Contains(t, err.Error(), "client domain is not allowed")
	}
	require.Error(t, r.Allowed(ctx, org, "x"), "not a client_id URL")

	// A failed read of the domains refuses, as an internal error: never
	// allowed, never mistaken for a domain refusal.
	failing := oauth.NewCIMDResolver(pool, http.DefaultClient, func(context.Context, uuid.UUID) ([]string, error) {
		return nil, errors.New("settings unavailable")
	})
	err := failing.Allowed(ctx, org, "https://client.example.com/c.json")
	require.Error(t, err)
	assert.NotErrorIs(t, err, apperr.ErrPermissionDenied)
	require.NoError(t, failing.Allowed(ctx, org, oauth.ClientCLI), "werbot-cli needs no domains")
}
