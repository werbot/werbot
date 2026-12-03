package inventory_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// poolCA is fakeHostCA that, like identity.Service, takes a connection from
// the pool for every call.
type poolCA struct {
	*fakeHostCA
	pool *pgxpool.Pool
}

func (c poolCA) use(ctx context.Context) error {
	conn, err := c.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	_, err = conn.Exec(ctx, "SELECT 1")
	return err
}

func (c poolCA) SignHostCert(ctx context.Context, org uuid.UUID, pub ssh.PublicKey, principals []string, serial uint64) (*ssh.Certificate, int, error) {
	if err := c.use(ctx); err != nil {
		return nil, 0, err
	}
	return c.fakeHostCA.SignHostCert(ctx, org, pub, principals, serial)
}

func (c poolCA) CAKeys(ctx context.Context, org uuid.UUID) (target, host []string, err error) {
	if err := c.use(ctx); err != nil {
		return nil, nil, err
	}
	return c.fakeHostCA.CAKeys(ctx, org)
}

// enrollAll runs every input at once and returns the errors in input order.
func enrollAll(h *inventory.Hosts, ins []inventory.EnrollInput, timeout time.Duration) []error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	errs := make([]error, len(ins))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, in := range ins {
		wg.Go(func() {
			<-start
			_, errs[i] = h.Enroll(ctx, in)
		})
	}
	close(start)
	wg.Wait()
	return errs
}

// signedIn returns a signed enroll input of a new host key.
func signedIn(t *testing.T, token string, principals ...string) inventory.EnrollInput {
	s := newSigner(t)
	in := enrollIn(token, s.PublicKey(), principals...)
	in.Signature = signEnroll(t, s, in)
	return in
}

// TestEnrollNoPoolUnderLock: concurrent enrollments with one token in one
// organization, more than the pool has connections, all finish: no HostCA
// call waits for a connection while a lock is held (Ruling T5-b).
func TestEnrollNoPoolUnderLock(t *testing.T) {
	e := setupHosts(t)
	cfg, err := pgxpool.ParseConfig(e.pool.Config().ConnString())
	require.NoError(t, err)
	cfg.MaxConns = 2
	small, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(small.Close)
	hosts := inventory.NewHosts(small, inventory.New(small), poolCA{e.ca, small}, e.creds, nil, "")
	tok, raw := e.joinToken(t, nil, 0)

	ins := make([]inventory.EnrollInput, 6)
	for i := range ins {
		ins[i] = signedIn(t, raw, fmt.Sprintf("web-%d", i))
	}
	for i, err := range enrollAll(hosts, ins, 5*time.Second) {
		require.NoError(t, err, "enroll %d", i)
	}
	assert.Equal(t, len(ins), e.count(t, "SELECT count(*) FROM ssh_host"))
	assert.Equal(t, len(ins), e.uses(t, tok.ID))
}

// TestEnrollPrincipalRace: parallel enrollments of different keys claiming
// one principal through different tokens leave exactly one host (O1).
func TestEnrollPrincipalRace(t *testing.T) {
	e := setupHosts(t)
	ins := make([]inventory.EnrollInput, 8)
	for i := range ins {
		_, raw := e.joinToken(t, nil, 0)
		ins[i] = signedIn(t, raw, "web-1")
	}
	// Every enrollment signs before any enters its transaction.
	e.ca.barrier = &sync.WaitGroup{}
	e.ca.barrier.Add(len(ins))
	ok, taken := 0, 0
	for _, err := range enrollAll(e.hosts, ins, 10*time.Second) {
		switch {
		case err == nil:
			ok++
		case assert.ErrorIs(t, err, apperr.ErrFailedPrecondition):
			taken++
		}
	}
	assert.Equal(t, 1, ok)
	assert.Equal(t, len(ins)-1, taken)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host"))
}

// TestEnrollHostChangedMeanwhile: the transaction re-checks the host read
// before signing; a host that appeared, changed its serial or was revoked
// meanwhile refuses the enrollment and the signed certificate is discarded.
func TestEnrollHostChangedMeanwhile(t *testing.T) {
	e := setupHosts(t)
	ctx := context.Background()
	tok, raw := e.joinToken(t, nil, 0)
	exec := func(sql string, args ...any) func() {
		return func() {
			_, err := e.pool.Exec(ctx, sql, args...)
			require.NoError(t, err)
		}
	}

	in := signedIn(t, raw, "web-1")
	e.ca.onSign = exec(`INSERT INTO ssh_host (org_id, hostname, principals, host_key, host_key_fingerprint, cert_serial, cert_expires_at, ca_generation)
		VALUES ($1, 'race', '{race}', 'k', $2, 424242, now() + interval '1 day', 1)`, e.org, ssh.FingerprintSHA256(in.HostKey))
	_, err := e.hosts.Enroll(ctx, in)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.ErrorContains(t, err, "concurrent enroll; retry")
	assert.Equal(t, 0, e.uses(t, tok.ID))

	known := signedIn(t, raw, "web-2")
	en, err := e.hosts.Enroll(ctx, known)
	require.NoError(t, err)
	e.ca.onSign = exec("UPDATE ssh_host SET cert_serial = 7 WHERE id = $1", en.HostID)
	_, err = e.hosts.Enroll(ctx, known)
	require.ErrorIs(t, err, apperr.ErrUnavailable)

	e.ca.onSign = exec("UPDATE ssh_host SET revoked_at = now() WHERE id = $1", en.HostID)
	_, err = e.hosts.Enroll(ctx, known)
	require.ErrorIs(t, err, inventory.ErrHostRevoked)
	assert.Equal(t, 1, e.uses(t, tok.ID))

	// The token is checked again under its lock: revoked, expired or used up
	// while the certificate was signed.
	for name, c := range map[string]struct {
		sql  string
		uses int // set by sql; Enroll adds none
	}{
		"revoked":   {"UPDATE host_join_token SET revoked_at = now() WHERE id = $1", 0},
		"expired":   {"UPDATE host_join_token SET expires_at = now() WHERE id = $1", 0},
		"exhausted": {"UPDATE host_join_token SET uses = max_uses WHERE id = $1", 1},
	} {
		single, raw := e.joinToken(t, nil, 1)
		e.ca.onSign = exec(c.sql, single.ID)
		hosts := e.count(t, "SELECT count(*) FROM ssh_host")
		_, err = e.hosts.Enroll(ctx, signedIn(t, raw, "web-"+name))
		require.ErrorIs(t, err, inventory.ErrInvalidJoinToken, name)
		assert.Equal(t, hosts, e.count(t, "SELECT count(*) FROM ssh_host"), name)
		assert.Equal(t, c.uses, e.uses(t, single.ID), name)
	}
}
