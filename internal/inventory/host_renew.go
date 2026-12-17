package inventory

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// Renewal limits.
const (
	HostRenewNonceTTL = 60 * time.Second
	BeginRenewPerHost = 10 // BeginRenew calls per host per minute
	renewNonceSize    = 32
)

// ErrInvalidRenewal refuses a renewal whose nonce is unknown, spent, expired
// or of another host, or whose signature is not the host key's.
var ErrInvalidRenewal = fmt.Errorf("invalid renewal: %w", apperr.ErrPermissionDenied)

// errHostNotFound: no host of this id (in this organization).
var errHostNotFound = fmt.Errorf("host not found: %w", apperr.ErrNotFound)

// ErrHostKeyChanged refuses a renewal for another key than the enrolled one.
var ErrHostKeyChanged = fmt.Errorf("host key changed; run werbot host enroll: %w", apperr.ErrPermissionDenied)

// Renewal is what a renewed host needs.
type Renewal struct {
	Certificate              *ssh.Certificate
	TargetCAKeys, HostCAKeys []string
}

// hostState maps a missing host to ErrNotFound and a revoked one to ErrHostRevoked.
func hostState(revokedAt *time.Time, err error) error {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errHostNotFound
	case err != nil:
		return err
	case revokedAt != nil:
		return ErrHostRevoked
	}
	return nil
}

// BeginRenew returns a single-use nonce for hostID, valid for
// HostRenewNonceTTL. It is public: the rate limit comes first, and only this
// host's expired nonces are deleted (G16).
func (h *Hosts) BeginRenew(ctx context.Context, hostID uuid.UUID) ([]byte, error) {
	ok, err := rate.Allow(ctx, h.pool, "host_renew:"+hostID.String(), BeginRenewPerHost, time.Minute)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperr.ErrResourceExhausted
	}
	nonce := make([]byte, renewNonceSize)
	_, _ = rand.Read(nonce) // crypto/rand.Read never returns an error
	err = dbx.System(ctx, h.pool, dbx.ReasonEnroll, func(tx pgx.Tx) error {
		st := newStore(tx)
		host, err := st.GetSSHHostForRenew(ctx, hostID)
		if err := hostState(host.RevokedAt, err); err != nil {
			return err
		}
		if err := st.DeleteExpiredRenewNonces(ctx, hostID); err != nil {
			return err
		}
		return st.InsertRenewNonce(ctx, dbq.InsertRenewNonceParams{HostID: hostID, Nonce: nonce, TtlSeconds: HostRenewNonceTTL.Seconds()})
	})
	if err != nil {
		return nil, err
	}
	return nonce, nil
}

// Renew signs the stored host key again for the stored principals and
// serial. The nonce is spent first, in its own transaction, so a refused
// renewal spends it too. The CA is used with no lock held; the locking
// transaction re-checks the host (Ruling T5-b).
func (h *Hosts) Renew(ctx context.Context, hostID uuid.UUID, nonce, signature []byte, hostKey ssh.PublicKey) (Renewal, error) {
	host, err := h.spendNonce(ctx, hostID, nonce)
	if err != nil {
		return Renewal{}, err
	}
	key, err := verifyRenewal(hostID, nonce, signature, hostKey, host)
	if err != nil {
		return Renewal{}, err
	}
	cert, gen, err := h.ca.SignHostCert(ctx, host.OrgID, key, host.Principals, uint64(host.CertSerial)) //nolint:gosec // serial > 0
	if err != nil {
		return Renewal{}, err
	}
	out := Renewal{Certificate: cert}
	if out.TargetCAKeys, out.HostCAKeys, err = h.ca.CAKeys(ctx, host.OrgID); err != nil {
		return Renewal{}, err
	}
	err = dbx.System(ctx, h.pool, dbx.ReasonEnroll, func(tx pgx.Tx) error {
		return saveRenewal(ctx, newStore(tx), tx, hostID, host, out, gen)
	})
	if err != nil {
		return Renewal{}, err
	}
	return out, nil
}

// spendNonce deletes the nonce and reads its host; an unknown, expired or
// foreign nonce is ErrInvalidRenewal.
func (h *Hosts) spendNonce(ctx context.Context, hostID uuid.UUID, nonce []byte) (dbq.GetSSHHostForRenewRow, error) {
	var host dbq.GetSSHHostForRenewRow
	var spent int64
	err := dbx.System(ctx, h.pool, dbx.ReasonEnroll, func(tx pgx.Tx) (err error) {
		st := newStore(tx)
		spent, err = st.ConsumeRenewNonce(ctx, dbq.ConsumeRenewNonceParams{HostID: hostID, Nonce: nonce})
		if err != nil || spent == 0 {
			return err
		}
		host, err = st.GetSSHHostForRenew(ctx, hostID)
		return err
	})
	switch {
	case err != nil:
		return host, err
	case spent == 0:
		return host, ErrInvalidRenewal
	}
	return host, nil
}

// verifyRenewal refuses a revoked host, another key than the stored one and
// a signature of the renew payload not made by the stored key.
func verifyRenewal(hostID uuid.UUID, nonce, signature []byte, hostKey ssh.PublicKey, host dbq.GetSSHHostForRenewRow) (ssh.PublicKey, error) {
	if host.RevokedAt != nil {
		return nil, ErrHostRevoked
	}
	stored, _, _, _, err := ssh.ParseAuthorizedKey([]byte(host.HostKey))
	if err != nil {
		return nil, fmt.Errorf("inventory: stored host key: %w", err)
	}
	if hostKey == nil || !bytes.Equal(hostKey.Marshal(), stored.Marshal()) {
		return nil, ErrHostKeyChanged
	}
	var sig ssh.Signature
	if ssh.Unmarshal(signature, &sig) != nil || stored.Verify(sshca.RenewPayload(hostID, nonce), &sig) != nil {
		return nil, ErrInvalidRenewal
	}
	return stored, nil
}

// saveRenewal stores the renewed certificate when the CAs are still those it
// was signed under (Ruling T4-a) and the host is still the one read: not
// revoked, same key, serial and principals. Otherwise the signed certificate
// is discarded. Lock order: org_ca rows, then the host row.
func saveRenewal(ctx context.Context, st *dbq.Queries, tx pgx.Tx, hostID uuid.UUID, host dbq.GetSSHHostForRenewRow, out Renewal, gen int) error {
	if err := checkCAs(ctx, st, host.OrgID, out.Certificate, out.TargetCAKeys, out.HostCAKeys); err != nil {
		return err
	}
	now, err := st.LockSSHHostForRenew(ctx, dbq.LockSSHHostForRenewParams{ID: hostID, OrgID: host.OrgID})
	if err := hostState(now.RevokedAt, err); err != nil {
		return err
	}
	if now.HostKey != host.HostKey || now.CertSerial != host.CertSerial || !slices.Equal(now.Principals, host.Principals) {
		return errConcurrentEnroll
	}
	err = st.RenewSSHHost(ctx, dbq.RenewSSHHostParams{ID: hostID, OrgID: host.OrgID, CertExpiresAt: certExpiry(out.Certificate),
		CaGeneration: int32(gen)}) //nolint:gosec // small generation
	if err != nil {
		return err
	}
	return actor{kind: "system", ip: clientip.From(ctx)}.audit(ctx, tx, host.OrgID, "host.renew", "ssh_host", hostID,
		map[string]any{"host_id": hostID.String(), "ca_generation": gen})
}
