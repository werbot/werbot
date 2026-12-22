package identity

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// Purposes of the organization CAs in org_ca.
const (
	CAPurposeUser   = "user"   // signs the short-lived certificates of CLI users
	CAPurposeTarget = "target" // signs the certificates the gateway logs in to targets with
	CAPurposeHost   = "host"   // signs the host certificates of enrolled hosts
)

// ensureCA returns the organization's CA of purpose, creating it on first
// use. Concurrent first uses on any replica converge on one key: the first
// insert wins, the rest re-read.
func (s *Service) ensureCA(ctx context.Context, orgID uuid.UUID, purpose string) (dbq.GetOrgCARow, error) {
	var row dbq.GetOrgCARow
	err := dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		arg := dbq.GetOrgCAParams{OrgID: orgID, Purpose: purpose}
		var err error
		if row, err = st.GetOrgCA(ctx, arg); !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		ct, keyID, pub, err := s.sealNewCAKey(ctx, orgID)
		if err != nil {
			return err
		}
		err = st.InsertOrgCA(ctx, dbq.InsertOrgCAParams{OrgID: orgID, Purpose: purpose, Ciphertext: ct, KeyID: &keyID, PublicKey: pub})
		if err != nil {
			return err
		}
		row, err = st.GetOrgCA(ctx, arg)
		return err
	})
	if err != nil {
		return row, fmt.Errorf("%s CA: %w", purpose, err)
	}
	return row, nil
}

// sealNewCAKey generates an ed25519 CA key of orgID and returns its seed
// sealed with the key of orgID and its public key in authorized_keys format.
func (s *Service) sealNewCAKey(ctx context.Context, orgID uuid.UUID) (ct []byte, keyID, pub string, err error) {
	pk, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pk)
	if err != nil {
		return nil, "", "", err
	}
	if ct, keyID, err = s.cfg.Keys.Seal(ctx, orgID, priv.Seed()); err != nil {
		return nil, "", "", err
	}
	return ct, keyID, sshca.AuthorizedKey(sshPub), nil
}

// CAKeys returns the organization's target and host CA keys in
// authorized_keys format (current, plus next while rotating), creating both
// CAs on first use. A renewing host trusts every target key it gets.
func (s *Service) CAKeys(ctx context.Context, orgID uuid.UUID) (target, host []string, err error) {
	t, err := s.ensureCA(ctx, orgID, CAPurposeTarget)
	if err != nil {
		return nil, nil, err
	}
	h, err := s.ensureCA(ctx, orgID, CAPurposeHost)
	if err != nil {
		return nil, nil, err
	}
	return sshca.KeyLines(t.PublicKey, t.NextPublicKey), sshca.KeyLines(h.PublicKey, h.NextPublicKey), nil
}

// HostCAPublicKeys returns the host CA keys the gateway snapshot trusts
// (current, plus next while rotating). It never creates the CA: an
// organization without enrolled hosts has none and gets an empty list.
func (s *Service) HostCAPublicKeys(ctx context.Context, orgID uuid.UUID) ([]string, error) {
	var row dbq.GetHostCAKeysRow
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) (err error) {
		row, err = newStore(rd).GetHostCAKeys(ctx, orgID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("host CA: %w", err)
	}
	return sshca.KeyLines(row.PublicKey, row.NextPublicKey), nil
}

// SignHostCert signs the host key pub for principals with serial and returns
// the certificate and the CA generation that signed it: the current host CA
// key in standby, the next one (generation + 1) while rotating, so renewed
// hosts already hold certificates the finished rotation trusts.
func (s *Service) SignHostCert(ctx context.Context, orgID uuid.UUID, pub ssh.PublicKey, principals []string, serial uint64) (*ssh.Certificate, int, error) {
	row, err := s.ensureCA(ctx, orgID, CAPurposeHost)
	if err != nil {
		return nil, 0, err
	}
	gen, key := int(row.Generation), currentKey(row)
	if row.NextPublicKey != nil {
		gen, key = gen+1, nextKey(row)
	}
	ca, err := s.caSigner(ctx, orgID, key)
	if err != nil {
		return nil, 0, s.signError(orgID, err)
	}
	cert, err := sshca.SignHost(ca, pub, principals, serial, time.Now())
	if err != nil {
		return nil, 0, s.signError(orgID, err)
	}
	return cert, gen, nil
}
