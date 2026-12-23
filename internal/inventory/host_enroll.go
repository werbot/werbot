package inventory

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// Enroll limits.
const (
	MaxHostPrincipals = 32
	EnrollPerIP       = 30 // Enroll calls per client IP per minute
	maxHostName       = 253
)

// ErrInvalidHostSignature refuses an Enroll not signed by its host key over
// this very request (Ruling T5-a).
var ErrInvalidHostSignature = fmt.Errorf("invalid host key signature: %w", apperr.ErrPermissionDenied)

// errConcurrentEnroll: the host changed between signing and the transaction;
// the signed certificate is discarded and the client retries.
var errConcurrentEnroll = fmt.Errorf("concurrent enroll; retry: %w", apperr.ErrUnavailable)

// RegisterInput asks Enroll to add an ssh resource for the host.
type RegisterInput struct {
	Name, Login string
	Labels      map[string]string // the join token's labels override these
	PoolID      *uuid.UUID        // nil: the only pool of the organization, or none
}

// EnrollInput is a host asking for a certificate of its host key.
type EnrollInput struct {
	Token, Hostname string
	Principals      []string
	HostKey         ssh.PublicKey // ssh-ed25519
	Signature       []byte        // ssh wire signature of sshca.EnrollPayload by HostKey
	Register        *RegisterInput
	IP              netip.Addr
}

// HostEnrollment is what an enrolled host needs.
type HostEnrollment struct {
	HostID                   uuid.UUID
	Certificate              *ssh.Certificate
	TargetCAKeys, HostCAKeys []string
	ResourceID               *uuid.UUID
}

func validPrincipal(p string) bool {
	return p != "" && len(p) <= maxHostName && !strings.ContainsFunc(p, func(r rune) bool {
		return strings.ContainsRune("*?,", r) || unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func validateEnroll(in EnrollInput) error {
	if in.HostKey == nil || in.HostKey.Type() != ssh.KeyAlgoED25519 {
		return invalid("host key must be one ssh-ed25519 key")
	}
	if in.Hostname == "" || len(in.Hostname) > maxHostName || strings.ContainsFunc(in.Hostname, unicode.IsControl) {
		return invalid("hostname must be 1 to %d characters without control characters", maxHostName)
	}
	if len(in.Principals) == 0 || len(in.Principals) > MaxHostPrincipals {
		return invalid("principals must number 1 to %d", MaxHostPrincipals)
	}
	for _, p := range in.Principals {
		if !validPrincipal(p) {
			return invalid("principal %q must be 1 to %d characters without *, ?, comma, spaces or control characters", p, maxHostName)
		}
	}
	return nil
}

// verifyHostSignature checks that the holder of the host key signed this
// request: without it a join token holder could rewrite a known host.
func verifyHostSignature(in EnrollInput) error {
	var sig ssh.Signature
	if ssh.Unmarshal(in.Signature, &sig) != nil ||
		in.HostKey.Verify(sshca.EnrollPayload(in.Token, in.Hostname, in.Principals, in.HostKey), &sig) != nil {
		return ErrInvalidHostSignature
	}
	return nil
}

// enrollment is the state of one Enroll.
type enrollment struct {
	in          EnrollInput
	fingerprint string
	tok         dbq.LockHostJoinTokenRow
	host        dbq.LockSSHHostByKeyRow // zero for a new host
	isNew       bool
	serial      uint64
	cert        *ssh.Certificate // signed before the transaction, returned only after its commit
	gen         int
	created     bool // the resource was registered now
	out         HostEnrollment
}

// Enroll signs the host key of a host holding a join token and the host
// key's signature of the request. A known host key keeps its id and serial
// and spends no use of the token; a revoked one is refused. The CA is used
// before the locking transaction, which re-checks what was read (Ruling
// T5-b). After the commit a resource without a primary credential gets
// ssh_ca, so enrolling again repairs a failure between the two steps.
func (h *Hosts) Enroll(ctx context.Context, in EnrollInput) (HostEnrollment, error) {
	ok, err := rate.Allow(ctx, h.pool, "host_enroll:ip:"+in.IP.String(), EnrollPerIP, time.Minute)
	if err != nil {
		return HostEnrollment{}, err
	}
	if !ok {
		return HostEnrollment{}, apperr.ErrResourceExhausted
	}
	if err := validateEnroll(in); err != nil {
		return HostEnrollment{}, err
	}
	if err := verifyHostSignature(in); err != nil {
		return HostEnrollment{}, err
	}
	e := &enrollment{in: in, fingerprint: ssh.FingerprintSHA256(in.HostKey)}
	if err := h.prepare(ctx, e); err != nil {
		return HostEnrollment{}, err
	}
	if err := dbx.System(ctx, h.pool, dbx.ReasonEnroll, func(tx pgx.Tx) error { return h.enroll(ctx, newStore(tx), tx, e) }); err != nil {
		return HostEnrollment{}, err
	}
	e.out.Certificate = e.cert
	if err := h.ensureCredential(ctx, e); err != nil {
		return HostEnrollment{}, err
	}
	return e.out, nil
}

// prepare reads the token and the host in a short transaction of its own, which
// shares the lock of the organization, then asks the CA for its keys and the
// certificate while no lock is held.
func (h *Hosts) prepare(ctx context.Context, e *enrollment) error {
	err := dbx.System(ctx, h.pool, dbx.ReasonEnroll, func(tx pgx.Tx) error { return h.read(ctx, tx, e) })
	if err != nil {
		return err
	}
	if e.out.TargetCAKeys, e.out.HostCAKeys, err = h.ca.CAKeys(ctx, e.tok.OrgID); err != nil {
		return err
	}
	e.cert, e.gen, err = h.ca.SignHostCert(ctx, e.tok.OrgID, e.in.HostKey, e.in.Principals, e.serial)
	return err
}

// read finds the token, its organization and the host of the key; a known
// host keeps its serial, a new one draws one. An organization that is not active
// is refused here too: the CA makes its keys and the data key on first use.
func (h *Hosts) read(ctx context.Context, tx pgx.Tx, e *enrollment) error {
	st := newStore(tx)
	tok, err := st.FindHostJoinToken(ctx, hostTokenHash(e.in.Token))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidJoinToken
	}
	if err != nil {
		return err
	}
	if err := orgstate.RequireActive(ctx, tx, tok.OrgID); err != nil {
		return err
	}
	e.tok = dbq.LockHostJoinTokenRow(tok)
	host, err := st.FindSSHHostByKey(ctx, dbq.FindSSHHostByKeyParams{OrgID: tok.OrgID, HostKeyFingerprint: e.fingerprint})
	if e.isNew = errors.Is(err, pgx.ErrNoRows); err != nil && !e.isNew {
		return err
	}
	if !e.isNew {
		e.host, e.serial = dbq.LockSSHHostByKeyRow(host), uint64(host.CertSerial) //nolint:gosec // serial > 0
	}
	if err := admit(e); err != nil || !e.isNew {
		return err
	}
	return h.drawSerial(ctx, st, e)
}

// drawSerial picks a serial no host of the organization holds, drawing
// again once on a collision (G5).
func (h *Hosts) drawSerial(ctx context.Context, st *dbq.Queries, e *enrollment) error {
	for range 2 {
		e.serial = h.serial()
		taken, err := st.SSHHostSerialTaken(ctx, dbq.SSHHostSerialTakenParams{OrgID: e.tok.OrgID, CertSerial: int64(e.serial)}) //nolint:gosec // 63-bit serial
		if err != nil || !taken {
			return err
		}
	}
	return errors.New("inventory: host certificate serial collided twice")
}

// admit refuses a revoked host and, for a new host, an exhausted token.
func admit(e *enrollment) error {
	switch {
	case !e.isNew && e.host.RevokedAt != nil:
		return ErrHostRevoked
	case e.isNew && e.tok.MaxUses != nil && e.tok.Uses >= *e.tok.MaxUses:
		return ErrInvalidJoinToken
	}
	return nil
}
