package credential_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// queries counts the statements and batches of a pool and of the pools made
// like it.
type queries struct{ n atomic.Int64 }

func (q *queries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	q.n.Add(1)
	return ctx
}

func (q *queries) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	q.n.Add(1)
	return ctx
}

func (*queries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData)     {}
func (*queries) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*queries) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// gatewayReads are what the start of a session and a gateway ask for, on a
// server with the key cached.
func gatewayReads(t testing.TB) (reads map[string]func() error, q *queries, legacy func()) {
	t.Helper()
	setup, url := dbtest.New(t)
	sys, f, b := dbtest.SystemPool(t, setup), dbtest.Seed(t, setup), box(t, key(1))
	cfg, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	q = &queries{}
	cfg.ConnConfig.Tracer = q
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	svc, ctx := newService(t, pool, b), context.Background()
	require.NoError(t, svc.Set(ctx, f.OrgID, f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, []byte("pw")))
	store, err := svc.CreateSecretStore(ctx, f.Principal(f.OwnerID), storeEnv{f: f}.approle())
	require.NoError(t, err)
	reads = map[string]func() error{
		"session":      func() error { _, err := svc.Reveal(ctx, f.OrgID, f.ResourceID, credential.SlotPrimary); return err },
		"secret store": func() error { _, err := svc.StoreAuthSecret(ctx, f.OrgID, f.GatewayID, store.ID); return err },
	}
	legacy = func() {
		for _, sql := range []string{"UPDATE credential SET ciphertext = $1, key_id = $2", "UPDATE secret_store SET auth_secret_ciphertext = $1, key_id = $2"} {
			ct, keyID, err := b.Seal([]byte("pw"))
			require.NoError(t, err)
			_, err = sys.Exec(ctx, sql, ct, keyID)
			require.NoError(t, err)
		}
	}
	return reads, q, legacy
}

// TestRevealCachedKeyNoQuery: a value sealed with the key of the organization
// costs the same statements as one of the installation key, which needs none
// for its key.
func TestRevealCachedKeyNoQuery(t *testing.T) {
	reads, q, legacy := gatewayReads(t)
	count := func() map[string]int64 {
		n := map[string]int64{}
		for name, read := range reads {
			before := q.n.Load()
			require.NoError(t, read())
			n[name] = q.n.Load() - before
		}
		return n
	}
	org := count()
	legacy()
	assert.Equal(t, count(), org)
	assert.Positive(t, org["session"], "control: the statements are counted")
}

func BenchmarkGatewayReads(b *testing.B) {
	reads, _, _ := gatewayReads(b)
	for name, read := range reads {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := read(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
