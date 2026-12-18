package inventory_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// fakeHostCA signs host certificates like identity.Service, with in-memory
// keys: the org_ca rows hold the public keys and the rotation state (the
// saving transactions of Enroll and Renew check them, Ruling T4-a), the
// private keys stay in signers. onSign, when set, runs once inside the next
// SignHostCert, after the CA state was read; barrier, when set, holds every
// SignHostCert until all of its count arrived.
type fakeHostCA struct {
	target, host ssh.Signer
	pool         *pgxpool.Pool
	sys          *pgxpool.Pool // werbot_system: test SQL
	signers      sync.Map      // authorized_keys line -> ssh.Signer
	onSign       func()
	barrier      *sync.WaitGroup
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	s, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return s
}

func newFakeHostCA(t *testing.T, pool *pgxpool.Pool) *fakeHostCA {
	f := &fakeHostCA{target: newSigner(t), host: newSigner(t), pool: pool, sys: dbtest.SystemPool(t, pool)}
	f.signers.Store(keyLine(f.host.PublicKey()), f.host)
	return f
}

func keyLine(pub ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

// ensure creates the organization's two CA rows on first use. Like
// identity.ensureCA it inserts only when no row exists, so it never waits
// for an uncommitted rotation of an existing row.
func (f *fakeHostCA) ensure(ctx context.Context, org uuid.UUID) error {
	_, err := f.sys.Exec(ctx, `INSERT INTO org_ca (org_id, purpose, ciphertext, key_id, public_key)
		SELECT $1, v.purpose, '\x00', 'fake', v.key FROM (VALUES ('target', $2::text), ('host', $3::text)) AS v(purpose, key)
		WHERE NOT EXISTS (SELECT 1 FROM org_ca WHERE org_id = $1) ON CONFLICT DO NOTHING`,
		org, keyLine(f.target.PublicKey()), keyLine(f.host.PublicKey()))
	return err
}

// rotateSQL starts a rotation of org $1's purpose $2 CA to the next key $3.
const rotateSQL = `UPDATE org_ca SET rotation_state = 'rotating', next_ciphertext = '\x00', next_key_id = 'fake-next',
	next_public_key = $3, rotation_started_at = clock_timestamp() WHERE org_id = $1 AND purpose = $2`

// nextKey makes a next CA key the fake can sign with.
func (f *fakeHostCA) nextKey(t *testing.T) ssh.Signer {
	next := newSigner(t)
	f.signers.Store(keyLine(next.PublicKey()), next)
	return next
}

func (f *fakeHostCA) SignHostCert(ctx context.Context, org uuid.UUID, pub ssh.PublicKey, principals []string, serial uint64) (*ssh.Certificate, int, error) {
	if f.barrier != nil {
		f.barrier.Done()
		f.barrier.Wait()
	}
	if err := f.ensure(ctx, org); err != nil {
		return nil, 0, err
	}
	var gen int
	var key string
	if err := f.sys.QueryRow(ctx, `SELECT generation + (next_public_key IS NOT NULL)::int, coalesce(next_public_key, public_key)
		FROM org_ca WHERE org_id = $1 AND purpose = 'host'`, org).Scan(&gen, &key); err != nil {
		return nil, 0, err
	}
	if f.onSign != nil {
		f.onSign()
		f.onSign = nil
	}
	ca, _ := f.signers.Load(key)
	c, err := sshca.SignHost(ca.(ssh.Signer), pub, principals, serial, time.Now())
	return c, gen, err
}

func (f *fakeHostCA) CAKeys(ctx context.Context, org uuid.UUID) (target, host []string, err error) {
	if err := f.ensure(ctx, org); err != nil {
		return nil, nil, err
	}
	rows, err := f.sys.Query(ctx, "SELECT purpose, public_key, next_public_key FROM org_ca WHERE org_id = $1", org)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var purpose, pub string
		var next *string
		if err := rows.Scan(&purpose, &pub, &next); err != nil {
			return nil, nil, err
		}
		keys := []string{pub}
		if next != nil {
			keys = append(keys, *next)
		}
		if purpose == "target" {
			target = keys
		} else {
			host = keys
		}
	}
	return target, host, rows.Err()
}

// startRotation starts a rotation of the organization's purpose CA, as
// identity.StartRotation does, and returns the next key.
func (f *fakeHostCA) startRotation(t *testing.T, org uuid.UUID, purpose string) ssh.Signer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, f.ensure(ctx, org))
	next := f.nextKey(t)
	_, err := f.sys.Exec(ctx, rotateSQL, org, purpose, keyLine(next.PublicKey()))
	require.NoError(t, err, "no org_ca row is locked while signing")
	return next
}

// finishRotation finishes a rotation of the organization's purpose CA, as
// identity.FinishRotation does: the next key becomes the current one.
func (f *fakeHostCA) finishRotation(t *testing.T, org uuid.UUID, purpose string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := f.sys.Exec(ctx, `UPDATE org_ca SET generation = generation + 1, ciphertext = next_ciphertext, key_id = next_key_id,
		public_key = next_public_key, next_ciphertext = NULL, next_key_id = NULL, next_public_key = NULL,
		rotation_state = 'standby', rotation_started_at = NULL WHERE org_id = $1 AND purpose = $2`, org, purpose)
	require.NoError(t, err, "no org_ca row is locked while signing")
}

// hostEnv is env plus Hosts over the fake CA and in-memory credentials.
type hostEnv struct {
	env
	hosts *inventory.Hosts
	ca    *fakeHostCA
	creds fakeCreds
}

func setupHosts(t *testing.T) hostEnv {
	t.Helper()
	e := setup(t)
	ca, creds := newFakeHostCA(t, e.pool), newFakeCreds()
	return hostEnv{env: e, hosts: inventory.NewHosts(e.pool, e.svc, ca, creds, nil, "http://werbot.test"), ca: ca, creds: creds}
}

func (e hostEnv) ownerP() principal.Principal {
	p, _ := principal.From(e.ctx)
	return p
}

func (e hostEnv) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.sys.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

// joinToken issues a token of the owner's organization.
func (e hostEnv) joinToken(t *testing.T, labels map[string]string, maxUses int) (inventory.HostJoinToken, string) {
	t.Helper()
	tok, raw, err := e.hosts.CreateJoinToken(e.ctx, e.ownerP(), "ci", labels, 0, maxUses)
	require.NoError(t, err)
	return tok, raw
}

// hostKeys keeps the private half of every host key the tests made, so
// enroll can sign the enroll payload with it.
var hostKeys sync.Map // string(public key wire form) -> ssh.Signer

func hostKey(t *testing.T) ssh.PublicKey {
	s := newSigner(t)
	hostKeys.Store(string(s.PublicKey().Marshal()), s)
	return s.PublicKey()
}

// signEnroll signs the enroll payload of in with s.
func signEnroll(t *testing.T, s ssh.Signer, in inventory.EnrollInput) []byte {
	t.Helper()
	sig, err := s.Sign(rand.Reader, sshca.EnrollPayload(in.Token, in.Hostname, in.Principals, in.HostKey))
	require.NoError(t, err)
	return ssh.Marshal(sig)
}

// enroll signs in with the private half of in.HostKey, when the test made
// one, and enrolls.
func (e hostEnv) enroll(t *testing.T, in inventory.EnrollInput) (inventory.HostEnrollment, error) {
	t.Helper()
	if in.HostKey != nil {
		if s, ok := hostKeys.Load(string(in.HostKey.Marshal())); ok {
			in.Signature = signEnroll(t, s.(ssh.Signer), in)
		}
	}
	return e.hosts.Enroll(context.Background(), in)
}
