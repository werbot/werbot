package session

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/session/dbq"
)

var (
	errNoNextKey      = fmt.Errorf("no next key: %w", apperr.ErrFailedPrecondition)
	errAnotherNextKey = fmt.Errorf("another next key waits: %w", apperr.ErrFailedPrecondition)
	// A parser may describe its input in an error, so its error is dropped.
	errSAMLKey  = errors.New("saml signing key: the stored key cannot be read")
	errSAMLCert = errors.New("saml signing key: the stored certificate cannot be read")
)

// Key is the key that signs for orgID now, never the next one; the first
// call makes it.
func (i *IdP) Key(ctx context.Context, orgID uuid.UUID) (samlidp.Key, error) {
	row, err := i.ensureKey(ctx, orgID)
	if err != nil {
		return samlidp.Key{}, err
	}
	cert, err := certOf(row.CertPem)
	if err != nil {
		return samlidp.Key{}, err
	}
	der, err := i.cfg.Keys.Open(ctx, orgID, row.KeyCiphertext, row.KeyID)
	if err != nil {
		return samlidp.Key{}, fmt.Errorf("saml signing key: %w", err)
	}
	key, _ := x509.ParsePKCS8PrivateKey(der)
	signer, ok := key.(crypto.Signer)
	if !ok {
		return samlidp.Key{}, errSAMLKey
	}
	return samlidp.Key{Signer: signer, Cert: cert}, nil
}

// storedKey is the key row of orgID, pgx.ErrNoRows before its first use.
func (i *IdP) storedKey(ctx context.Context, orgID uuid.UUID) (row dbq.SamlIdpKey, err error) {
	err = dbx.ReadInOrg(i.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = dbq.New(r).SAMLKey(ctx, orgID)
		return err
	})
	return row, err
}

// ensureKey is the stored key of orgID, made on first use. Parallel first
// calls each make one outside a transaction; the first insert wins and all
// of them read it.
func (i *IdP) ensureKey(ctx context.Context, orgID uuid.UUID) (row dbq.SamlIdpKey, err error) {
	if row, err = i.storedKey(ctx, orgID); !errors.Is(err, pgx.ErrNoRows) {
		return row, err
	}
	key, err := i.newKey(ctx, orgID)
	if err != nil {
		return row, err
	}
	err = dbx.InOrg(ctx, i.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		q := dbq.New(tx)
		if err = q.InsertSAMLKey(ctx, dbq.InsertSAMLKeyParams{OrgID: orgID, CertPem: key.certPEM, KeyCiphertext: key.sealed, KeyID: key.boxKeyID}); err != nil {
			return err
		}
		row, err = q.SAMLKey(ctx, orgID)
		return err
	})
	return row, err
}

// sealedKey is a new signing key as it is stored; boxKeyID names the key that
// sealed it.
type sealedKey struct {
	certPEM  string
	sealed   []byte
	boxKeyID string
}

// newKey makes a signing key of orgID. It takes a lot of CPU time and may wait for
// the key of the organization: call it outside a transaction.
func (i *IdP) newKey(ctx context.Context, orgID uuid.UUID) (sealedKey, error) {
	key, cert, err := samlidp.NewKey("Werbot SAML IdP "+orgID.String(), time.Now())
	if err != nil {
		return sealedKey{}, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return sealedKey{}, err
	}
	sealed, id, err := i.cfg.Keys.Seal(ctx, orgID, der)
	return sealedKey{certPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})), sealed: sealed, boxKeyID: id}, err
}

// certOf is the certificate stored as certPEM.
func certOf(certPEM string) (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return nil, errSAMLCert
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errSAMLCert
	}
	return cert, nil
}

// RotateKey makes the next key of p's organization, in place of one that
// waits already, or with promote puts the next key to use and drops the old
// one. Until then the current key signs and both certificates are published,
// so a service provider can learn the next one first. nextCertPEM names the
// certificate to promote, as Info returned it: a key that took its place is
// not promoted. Owners only, never an agent. Audit idp.saml_key.rotate.
func (i *IdP) RotateKey(ctx context.Context, p principal.Principal, promote bool, nextCertPEM string) (IdPInfo, error) {
	if p.IsAgent() || p.Role != principal.RoleOwner {
		return IdPInfo{}, apperr.ErrPermissionDenied
	}
	if promote {
		return i.changeKey(ctx, p, "promote", func(q *dbq.Queries) (dbq.SamlIdpKey, sealedKey, error) {
			row, err := q.PromoteSAMLKey(ctx, dbq.PromoteSAMLKeyParams{OrgID: p.OrgID, NextCert: nextCertPEM})
			if errors.Is(err, pgx.ErrNoRows) {
				err = notPromoted(ctx, q, p.OrgID)
			}
			return row, sealedKey{certPEM: row.CertPem, boxKeyID: row.KeyID}, err
		})
	}
	if _, err := i.ensureKey(ctx, p.OrgID); err != nil {
		return IdPInfo{}, err
	}
	next, err := i.newKey(ctx, p.OrgID)
	if err != nil {
		return IdPInfo{}, err
	}
	return i.changeKey(ctx, p, "next", func(q *dbq.Queries) (dbq.SamlIdpKey, sealedKey, error) {
		row, err := q.SetNextSAMLKey(ctx, dbq.SetNextSAMLKeyParams{OrgID: p.OrgID, CertPem: next.certPEM, KeyCiphertext: next.sealed, KeyID: next.boxKeyID})
		return row, next, err
	})
}

// notPromoted is why a promotion changed no row: no next key, or one with
// another certificate.
func notPromoted(ctx context.Context, q *dbq.Queries, orgID uuid.UUID) error {
	row, err := q.SAMLKey(ctx, orgID)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && row.NextCertPem == nil:
		return errNoNextKey
	case err != nil:
		return err
	}
	return errAnotherNextKey
}

// changeKey runs change, which returns the changed row and the key it made
// or promoted, and audits it as stage in one transaction.
func (i *IdP) changeKey(ctx context.Context, p principal.Principal, stage string, change func(*dbq.Queries) (dbq.SamlIdpKey, sealedKey, error)) (IdPInfo, error) {
	var row dbq.SamlIdpKey
	err := dbx.InOrg(ctx, i.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		var key sealedKey
		var err error
		if row, key, err = change(dbq.New(tx)); err != nil {
			return err
		}
		cert, err := certOf(key.certPEM)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(cert.Raw)
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "idp.saml_key.rotate",
			TargetType: "saml_idp_key", TargetID: p.OrgID.String(), IP: clientip.From(ctx),
			Data: map[string]any{"stage": stage, "key_id": key.boxKeyID, "cert_sha256": hex.EncodeToString(sum[:])},
		})
	})
	if err != nil {
		return IdPInfo{}, err
	}
	return i.info(row)
}
