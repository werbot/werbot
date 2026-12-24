package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// RotationGrace is how long FinishRotation waits for hosts to renew after
// StartRotation unless forced.
const RotationGrace = 72 * time.Hour

const rotationRotating = "rotating"

var (
	errRotating       = fmt.Errorf("rotation already in progress: %w", apperr.ErrFailedPrecondition)
	errNotRotating    = fmt.Errorf("no rotation in progress: %w", apperr.ErrFailedPrecondition)
	errUserCertsValid = fmt.Errorf("user certificates signed by the previous key are still valid: %w", apperr.ErrFailedPrecondition)
)

// CA is an organization CA, or the AS key, as owners and admins see it:
// public keys and the key stores holding the keys ("" when built in).
type CA struct {
	Purpose                                 string
	Generation                              int
	PublicKey, NextPublicKey, RotationState string
	RotationStartedAt                       *time.Time
	// non-revoked, unexpired hosts not renewed since the rotation started;
	// 0 in standby and for the user CA and the AS key
	HostsPending           int
	KeyStore, NextKeyStore string
}

// toCA converts row, counting the hosts a target or host CA rotation still
// waits for.
func toCA(ctx context.Context, st *dbq.Queries, row dbq.OrgCa) (CA, error) {
	ca := CA{Purpose: row.Purpose, Generation: int(row.Generation), PublicKey: row.PublicKey,
		RotationState: row.RotationState, RotationStartedAt: row.RotationStartedAt}
	if row.NextPublicKey != nil {
		ca.NextPublicKey = *row.NextPublicKey
	}
	if row.KeyStore != nil {
		ca.KeyStore = *row.KeyStore
	}
	if row.NextKeyStore != nil {
		ca.NextKeyStore = *row.NextKeyStore
	}
	if row.RotationStartedAt == nil || row.Purpose == CAPurposeUser {
		return ca, nil
	}
	n, err := st.HostsPendingRotation(ctx, dbq.HostsPendingRotationParams{OrgID: row.OrgID, StartedAt: *row.RotationStartedAt})
	ca.HostsPending = int(n)
	return ca, err
}

// caAdmin refuses callers other than owners and admins, purposes other
// than the CA ones and, for the AS key, which signs for the whole
// installation, callers other than instance admins.
func caAdmin(ctx context.Context, p principal.Principal, purpose string) error {
	if !p.Manager() {
		return apperr.ErrPermissionDenied
	}
	switch purpose {
	case CAPurposeUser, CAPurposeTarget, CAPurposeHost:
		return nil
	case CAPurposeOAuth:
		return principal.RequireInstanceAdmin(principal.With(ctx, p))
	}
	return fmt.Errorf("unknown CA purpose: %w", apperr.ErrInvalidArgument)
}

// ListCAs returns the caller's organization's user, target and host CAs, in
// that order, then the AS key for instance admins; owners and admins only. It
// creates them on first use, but only in an active organization and not for support:
// nothing is made in one that can only be read, nor by somebody who only reads. The
// CAs may then be missing.
func (s *Service) ListCAs(ctx context.Context, p principal.Principal) ([]CA, error) {
	if !p.Manager() {
		return nil, apperr.ErrPermissionDenied
	}
	if p.OrgState == orgstate.Active && p.SupportRequestID == nil {
		if err := s.ensureCAs(ctx, p.OrgID); err != nil {
			return nil, err
		}
	}
	var cas []CA
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		rows, err := st.ListOrgCAs(ctx, p.OrgID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			ca, err := toCA(ctx, st, row)
			if err != nil {
				return err
			}
			cas = append(cas, ca)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.withOAuthCA(ctx, p, cas)
}

// ensureCAs creates the CAs that orgID does not have yet.
func (s *Service) ensureCAs(ctx context.Context, orgID uuid.UUID) error {
	for _, purpose := range []string{CAPurposeUser, CAPurposeTarget, CAPurposeHost} {
		if _, err := s.ensureCA(ctx, orgID, purpose); err != nil {
			return err
		}
	}
	return nil
}

// StartRotation adds a next key to the CA of purpose and moves it to
// rotating: the gateways trust both host keys, renewing hosts get both target
// keys and next-generation host certificates. The next key is built in when
// keyStore is "", else made in the organization's key store keyStore.
func (s *Service) StartRotation(ctx context.Context, p principal.Principal, purpose, keyStore string) (CA, error) {
	if err := caAdmin(ctx, p, purpose); err != nil {
		return CA{}, err
	}
	if purpose == CAPurposeOAuth {
		return s.startOAuthRotation(ctx, p, keyStore)
	}
	// The CA and the next key are made before the row lock: no other pool
	// use while it is held, and no key is made for a CA already rotating.
	row, err := s.ensureCA(ctx, p.OrgID, purpose)
	if err != nil {
		return CA{}, err
	}
	if row.RotationState == rotationRotating {
		return CA{}, errRotating
	}
	key, err := s.newCAKey(ctx, p.OrgID, purpose, keyStore)
	if err != nil {
		return CA{}, err
	}
	ca, err := s.rotate(ctx, p, purpose, "ca.rotation.start", func(st *dbq.Queries, locked CA) (dbq.OrgCa, map[string]any, error) {
		if locked.RotationState == rotationRotating {
			return dbq.OrgCa{}, nil, errRotating
		}
		row, err := st.StartOrgCARotation(ctx, dbq.StartOrgCARotationParams{NextCiphertext: key.ciphertext, NextKeyID: key.keyID,
			NextKeyStore: key.store, NextKeyRef: key.ref, NextPublicKey: key.pub, OrgID: p.OrgID, Purpose: purpose})
		return row, withKeyStore(map[string]any{}, keyStore), err
	})
	s.logOrphan(keyStore, key.ref, err)
	return ca, err
}

// FinishRotation makes the next key of the CA of purpose current and drops
// the old one. Without force it waits until every host renewed or
// RotationGrace passed: a host that never renewed lacks the new target key
// (target CA) or a next-generation certificate (host CA) and loses access
// once the old key is dropped.
func (s *Service) FinishRotation(ctx context.Context, p principal.Principal, purpose string, force bool) (CA, error) {
	if err := caAdmin(ctx, p, purpose); err != nil {
		return CA{}, err
	}
	if purpose == CAPurposeOAuth {
		return s.finishOAuthRotation(ctx, p, force)
	}
	return s.rotate(ctx, p, purpose, "ca.rotation.finish", func(st *dbq.Queries, locked CA) (dbq.OrgCa, map[string]any, error) {
		if err := finishRefusal(locked, force); err != nil {
			return dbq.OrgCa{}, nil, err
		}
		row, err := st.FinishOrgCARotation(ctx, dbq.FinishOrgCARotationParams{OrgID: p.OrgID, Purpose: purpose})
		data := map[string]any{"force": force}
		if purpose != CAPurposeUser {
			data["hosts_pending"] = locked.HostsPending
		}
		if err == nil && row.KeyStore != nil {
			data["key_store"] = *row.KeyStore
		}
		return row, data, err
	})
}

// finishRefusal is why the rotation of locked may not finish yet: none
// runs, or, unless forced, user certificates of the previous key are still
// valid (user CA) or hosts did not renew within RotationGrace (target and
// host CAs).
func finishRefusal(locked CA, force bool) error {
	switch {
	case locked.RotationState != rotationRotating:
		return errNotRotating
	case force:
		return nil
	case locked.Purpose == CAPurposeUser && time.Since(*locked.RotationStartedAt) < oauth.RotationSettle+sshca.UserCertTTL:
		return errUserCertsValid
	case locked.HostsPending > 0 && time.Since(*locked.RotationStartedAt) < RotationGrace:
		return fmt.Errorf("%d hosts not renewed: %w", locked.HostsPending, apperr.ErrFailedPrecondition)
	}
	return nil
}

// rotationStep changes the locked CA and returns the changed row and the
// audit data beyond purpose and generation.
type rotationStep func(st *dbq.Queries, locked CA) (dbq.OrgCa, map[string]any, error)

// rotate runs step on the CA of purpose locked FOR UPDATE and audits action
// with the resulting generation, in one transaction of the caller's
// organization.
func (s *Service) rotate(ctx context.Context, p principal.Principal, purpose, action string, step rotationStep) (CA, error) {
	var ca CA
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		row, err := st.LockOrgCA(ctx, dbq.LockOrgCAParams{OrgID: p.OrgID, Purpose: purpose})
		if errors.Is(err, pgx.ErrNoRows) { // a CA not made yet has no rotation
			return errNotRotating
		}
		if err != nil {
			return err
		}
		locked, err := toCA(ctx, st, row)
		if err != nil {
			return err
		}
		row, data, err := step(st, locked)
		if err != nil {
			return err
		}
		if ca, err = toCA(ctx, st, row); err != nil {
			return err
		}
		return auditRotation(ctx, tx, p, action, "org_ca", ca, data)
	})
	return ca, err
}

// auditRotation audits action on ca in p's organization in tx: data plus
// the purpose and the generation of ca.
func auditRotation(ctx context.Context, tx pgx.Tx, p principal.Principal, action, targetType string, ca CA, data map[string]any) error {
	data["purpose"], data["generation"] = ca.Purpose, ca.Generation
	return auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: action,
		TargetType: targetType, TargetID: ca.Purpose, IP: clientip.From(ctx), Data: data,
	})
}

// withKeyStore adds the key store of the key a rotation moves to, if any, to
// the audit data.
func withKeyStore(data map[string]any, keyStore string) map[string]any {
	if keyStore != "" {
		data["key_store"] = keyStore
	}
	return data
}
