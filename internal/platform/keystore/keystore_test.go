package keystore_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// license is a mutable grant of one key store kind.
type license struct{ enforce, configure atomic.Bool }

func (l *license) grant() (enforce, configure bool) { return l.enforce.Load(), l.configure.Load() }

// grants is l for every organization, as without a source of plans.
func (l *license) grants() keystore.Grants {
	return keystore.Grants{License: l.grant, Org: func(context.Context, uuid.UUID) (enforce, configure bool) { return l.grant() }}
}

// granted is a license with both grants set.
func granted() *license {
	l := &license{}
	l.enforce.Store(true)
	l.configure.Store(true)
	return l
}

// countingStore counts the Create calls of its store.
type countingStore struct {
	keystore.Store
	creates atomic.Int64
}

func (s *countingStore) Create(ctx context.Context, orgID uuid.UUID, name string) (string, crypto.PublicKey, error) {
	s.creates.Add(1)
	return s.Store.Create(ctx, orgID, name)
}

// foreignKeyStore answers Create with pub, whatever key it holds.
type foreignKeyStore struct {
	*keystoretest.Store
	pub crypto.PublicKey
}

func (s foreignKeyStore) Create(ctx context.Context, orgID uuid.UUID, name string) (string, crypto.PublicKey, error) {
	ref, _, err := s.Store.Create(ctx, orgID, name)
	return ref, s.pub, err
}

// newRegistry is a registry of the keystoretest kind "test" under l.
func newRegistry(t *testing.T, l *license) (*keystore.Registry, *keystoretest.Store, *metrics.Registry) {
	t.Helper()
	m := metrics.NewRegistry()
	r := keystore.NewRegistry(m)
	st := keystoretest.New("test")
	require.NoError(t, r.Add(st, l.grants()))
	return r, st, m
}

// digest is SHA-256 of s.
func digest(s string) []byte {
	d := sha256.Sum256([]byte(s))
	return d[:]
}

// scrape is the metrics text of m.
func scrape(t *testing.T, m *metrics.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	return rec.Body.String()
}

func TestRegistryAdd(t *testing.T) {
	r := keystore.NewRegistry(metrics.NewRegistry())
	require.NoError(t, r.Add(keystoretest.New("test"), granted().grants()))
	require.NoError(t, r.Add(keystoretest.New("aws_kms"), granted().grants()))
	assert.Equal(t, []string{"aws_kms", "test"}, r.Kinds())
	assert.EqualError(t, r.Add(keystoretest.New("test"), granted().grants()), `sdk: key store "test" already registered`)
	for _, kind := range []string{"", "Bad", "1kms", "a-b", "a23456789012345678901234567890123"} {
		assert.EqualError(t, r.Add(keystoretest.New(kind), granted().grants()), `sdk: invalid key store kind "`+kind+`"`, kind)
	}
	assert.Equal(t, []string{"aws_kms", "test"}, r.Kinds(), "refused kinds are not added")
}

func TestRegistryCreate(t *testing.T) {
	r, st, _ := newRegistry(t, granted())
	ref, pub, err := r.Create(t.Context(), "test", uuid.New(), keystore.Name("target", time.Now()))
	require.NoError(t, err)
	assert.Len(t, ref, 16)
	assert.Equal(t, elliptic.P256(), pub.Curve)
	assert.Equal(t, int64(1), st.Signs.Load(), "one self-check signature")
}

func TestRegistryCreateRejects(t *testing.T) {
	org := uuid.New()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	t.Run("grant", func(t *testing.T) {
		l := granted()
		r := keystore.NewRegistry(metrics.NewRegistry())
		st := &countingStore{Store: keystoretest.New("test")}
		require.NoError(t, r.Add(st, l.grants()))
		_, _, err := r.Create(t.Context(), "test", org, "k")
		require.NoError(t, err, "positive control: licensed")
		require.Equal(t, int64(1), st.creates.Load())

		_, _, err = r.Create(t.Context(), "x", org, "k")
		require.ErrorIs(t, err, apperr.ErrInvalidArgument)
		assert.ErrorContains(t, err, `unknown key store "x"`)

		l.enforce.Store(false)
		l.configure.Store(false)
		_, _, err = r.Create(t.Context(), "test", org, "k")
		require.ErrorIs(t, err, apperr.ErrPermissionDenied)
		assert.ErrorContains(t, err, "feature not licensed")

		l.enforce.Store(true)
		_, _, err = r.Create(t.Context(), "test", org, "k")
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		assert.ErrorContains(t, err, "license expired")
		assert.Equal(t, int64(1), st.creates.Load(), "no store call without the grants")
	})

	t.Run("store error", func(t *testing.T) {
		r, st, _ := newRegistry(t, granted())
		st.Err = errors.New("boom")
		_, _, err := r.Create(t.Context(), "test", org, "k")
		require.ErrorIs(t, err, keystore.ErrUnavailable)
		assert.EqualError(t, err, "key store unavailable: test: boom")
	})

	for name, pub := range map[string]crypto.PublicKey{"rsa": &rsaKey.PublicKey, "p384": &p384.PublicKey, "ed25519": edPub} {
		t.Run(name, func(t *testing.T) {
			r := keystore.NewRegistry(metrics.NewRegistry())
			require.NoError(t, r.Add(foreignKeyStore{Store: keystoretest.New("test"), pub: pub}, granted().grants()))
			log := captureLog(t)
			_, _, err := r.Create(t.Context(), "test", org, "k")
			require.ErrorIs(t, err, apperr.ErrInvalidArgument)
			assert.ErrorContains(t, err, "key store returned a non-P-256 key")
			assert.Contains(t, log.String(), `msg="orphaned key store key" kind=test org_id=`+org.String()+` ref=`)
		})
	}

	t.Run("self-check", func(t *testing.T) {
		r, st, _ := newRegistry(t, granted())
		log := captureLog(t)
		_, _, err := r.Create(t.Context(), "test", org, "k")
		require.NoError(t, err)
		assert.Empty(t, log.String(), "positive control: a kept key is no orphan")
		st.Mismatch = true
		_, _, err = r.Create(t.Context(), "test", org, "k")
		require.ErrorIs(t, err, apperr.ErrInvalidArgument)
		assert.ErrorContains(t, err, "key store self-check failed")
		assert.Equal(t, int64(2), st.Signs.Load(), "the self-check signed")
		assert.Contains(t, log.String(), `msg="orphaned key store key" kind=test org_id=`+org.String()+` ref=`)
	})
}

// captureLog sends the default logger to the returned buffer until t ends.
func captureLog(t *testing.T) *bytes.Buffer {
	var log bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &log
}

func TestRegistrySigner(t *testing.T) {
	r, st, _ := newRegistry(t, granted())
	org := uuid.New()
	ref, pub, err := r.Create(t.Context(), "test", org, "k")
	require.NoError(t, err)
	resolves, signs := st.Resolves.Load(), st.Signs.Load()

	s := r.Signer("test", org, ref, pub)
	assert.Same(t, pub, s.Public())
	assert.Equal(t, resolves, st.Resolves.Load(), "Public calls no store")

	d := digest("payload")
	sig1, err := s.Sign(rand.Reader, d, crypto.SHA256)
	require.NoError(t, err)
	sig2, err := s.Sign(rand.Reader, d, crypto.SHA256)
	require.NoError(t, err)
	assert.True(t, ecdsa.VerifyASN1(pub, d, sig1))
	assert.True(t, ecdsa.VerifyASN1(pub, d, sig2))
	assert.Equal(t, resolves+1, st.Resolves.Load(), "the store signer is resolved once")
	assert.Equal(t, signs+2, st.Signs.Load(), "every Sign reaches the store: no signature cache")
}

func TestRegistrySignerUnavailable(t *testing.T) {
	l := granted()
	r, st, _ := newRegistry(t, l)
	org := uuid.New()
	ref, pub, err := r.Create(t.Context(), "test", org, "k")
	require.NoError(t, err)
	s := r.Signer("test", org, ref, pub)
	d := digest("payload")
	_, err = s.Sign(rand.Reader, d, crypto.SHA256)
	require.NoError(t, err, "positive control")

	st.Err = errors.New("boom")
	_, err = s.Sign(rand.Reader, d, crypto.SHA256)
	require.ErrorIs(t, err, keystore.ErrUnavailable)
	assert.EqualError(t, err, "key store unavailable: test: boom")
	st.Err = nil
	resolves := st.Resolves.Load()
	_, err = s.Sign(rand.Reader, d, crypto.SHA256)
	require.NoError(t, err)
	assert.Equal(t, resolves+1, st.Resolves.Load(), "an error drops the cached store signer")

	resolves, signs := st.Resolves.Load(), st.Signs.Load()
	l.enforce.Store(false)
	l.configure.Store(false)
	_, err = s.Sign(rand.Reader, d, crypto.SHA256)
	require.ErrorIs(t, err, keystore.ErrUnavailable)
	assert.EqualError(t, err, "key store unavailable: test not licensed")
	assert.Equal(t, resolves, st.Resolves.Load(), "no store call without Enforce")
	assert.Equal(t, signs, st.Signs.Load(), "no store call without Enforce")

	l.enforce.Store(true)
	sig, err := s.Sign(rand.Reader, d, crypto.SHA256)
	require.NoError(t, err, "an expired license keeps signing")
	assert.True(t, ecdsa.VerifyASN1(pub, d, sig))

	_, err = r.Signer("x", org, ref, pub).Sign(rand.Reader, d, crypto.SHA256)
	require.ErrorIs(t, err, keystore.ErrUnavailable)
	assert.EqualError(t, err, "key store unavailable: x not licensed")

	_, err = r.Signer("test", org, "missing", pub).Sign(rand.Reader, d, crypto.SHA256)
	require.ErrorIs(t, err, keystore.ErrUnavailable, "an unknown key")
}

func TestRegistryMetrics(t *testing.T) {
	l := granted()
	r, st, m := newRegistry(t, l)
	org := uuid.New()
	ref, pub, err := r.Create(t.Context(), "test", org, "k")
	require.NoError(t, err)
	s := r.Signer("test", org, ref, pub)
	_, err = s.Sign(rand.Reader, digest("x"), crypto.SHA256)
	require.NoError(t, err)
	st.Err = errors.New("boom")
	_, err = s.Sign(rand.Reader, digest("x"), crypto.SHA256)
	require.Error(t, err)
	out := scrape(t, m)
	assert.Contains(t, out, `werbot_key_store_sign_seconds_count{kind="test"} 1`)
	assert.Contains(t, out, `werbot_key_store_sign_seconds_bucket{kind="test",le="0.005"}`)
	assert.Contains(t, out, `werbot_key_store_sign_seconds_bucket{kind="test",le="5"}`)
	assert.Contains(t, out, `werbot_key_store_sign_errors_total{kind="test"} 1`)

	l.enforce.Store(false)
	_, err = s.Sign(rand.Reader, digest("x"), crypto.SHA256)
	require.ErrorIs(t, err, keystore.ErrUnavailable)
	assert.Contains(t, scrape(t, m), `werbot_key_store_sign_errors_total{kind="test"} 2`, "an unlicensed Sign counts as failed")
}

func TestKeyStoreName(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.FixedZone("MSK", 3*3600))
	assert.Equal(t, "werbot-target-20261114t090000", keystore.Name("target", now))
}
