package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// RotationGrace is how long FinishRotation waits for hosts to renew after
// StartRotation unless forced.
const RotationGrace = 72 * time.Hour

const rotationRotating = "rotating"

var (
	errRotating    = fmt.Errorf("rotation already in progress: %w", apperr.ErrFailedPrecondition)
	errNotRotating = fmt.Errorf("no rotation in progress: %w", apperr.ErrFailedPrecondition)
)

// CA is an organization CA as owners and admins see it: public keys only.
type CA struct {
	Purpose                                 string
	Generation                              int
	PublicKey, NextPublicKey, RotationState string
	RotationStartedAt                       *time.Time
	// non-revoked, unexpired hosts not renewed since the rotation started; 0 in standby
	HostsPending int
}

// toCA converts row, counting the hosts its rotation still waits for.
func toCA(ctx context.Context, st Store, row dbq.OrgCa) (CA, error) {
	ca := CA{Purpose: row.Purpose, Generation: int(row.Generation), PublicKey: row.PublicKey,
		RotationState: row.RotationState, RotationStartedAt: row.RotationStartedAt}
	if row.NextPublicKey != nil {
		ca.NextPublicKey = *row.NextPublicKey
	}
	if row.RotationStartedAt == nil {
		return ca, nil
	}
	n, err := st.HostsPendingRotation(ctx, dbq.HostsPendingRotationParams{OrgID: row.OrgID, StartedAt: *row.RotationStartedAt})
	ca.HostsPending = int(n)
	return ca, err
}

// caAdmin refuses callers other than owners and admins and purposes other
// than the org_ca ones.
func caAdmin(p principal.Principal, purpose string) error {
	if !p.Manager() {
		return apperr.ErrPermissionDenied
	}
	if purpose != CAPurposeTarget && purpose != CAPurposeHost {
		return fmt.Errorf("unknown CA purpose: %w", apperr.ErrInvalidArgument)
	}
	return nil
}

// ListCAs returns the caller's organization's target and host CAs, in that
// order, creating them on first use; owners and admins only.
func (s *Service) ListCAs(ctx context.Context, p principal.Principal) ([]CA, error) {
	if !p.Manager() {
		return nil, apperr.ErrPermissionDenied
	}
	if _, _, err := s.CAKeys(ctx, p.OrgID); err != nil {
		return nil, err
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
	return cas, err
}

// StartRotation adds a next key to the CA of purpose and moves it to
// rotating: the gateways trust both host keys, renewing hosts get both target
// keys and next-generation host certificates.
func (s *Service) StartRotation(ctx context.Context, p principal.Principal, purpose string) (CA, error) {
	if err := caAdmin(p, purpose); err != nil {
		return CA{}, err
	}
	// The CA and the next key are made before the row lock: no other pool
	// use while it is held.
	if _, err := s.ensureCA(ctx, p.OrgID, purpose); err != nil {
		return CA{}, err
	}
	ct, keyID, pub, err := s.sealNewCAKey()
	if err != nil {
		return CA{}, err
	}
	return s.rotate(ctx, p, purpose, "ca.rotation.start", func(st Store, locked CA) (dbq.OrgCa, map[string]any, error) {
		if locked.RotationState == rotationRotating {
			return dbq.OrgCa{}, nil, errRotating
		}
		row, err := st.StartOrgCARotation(ctx, dbq.StartOrgCARotationParams{
			NextCiphertext: ct, NextKeyID: keyID, NextPublicKey: pub, OrgID: p.OrgID, Purpose: purpose})
		return row, map[string]any{}, err
	})
}

// FinishRotation makes the next key of the CA of purpose current and drops
// the old one. Without force it waits until every host renewed or
// RotationGrace passed: a host that never renewed lacks the new target key
// (target CA) or a next-generation certificate (host CA) and loses access
// once the old key is dropped.
func (s *Service) FinishRotation(ctx context.Context, p principal.Principal, purpose string, force bool) (CA, error) {
	if err := caAdmin(p, purpose); err != nil {
		return CA{}, err
	}
	return s.rotate(ctx, p, purpose, "ca.rotation.finish", func(st Store, locked CA) (dbq.OrgCa, map[string]any, error) {
		if locked.RotationState != rotationRotating {
			return dbq.OrgCa{}, nil, errNotRotating
		}
		if !force && locked.HostsPending > 0 && time.Since(*locked.RotationStartedAt) < RotationGrace {
			return dbq.OrgCa{}, nil, fmt.Errorf("%d hosts not renewed: %w", locked.HostsPending, apperr.ErrFailedPrecondition)
		}
		row, err := st.FinishOrgCARotation(ctx, dbq.FinishOrgCARotationParams{OrgID: p.OrgID, Purpose: purpose})
		return row, map[string]any{"force": force, "hosts_pending": locked.HostsPending}, err
	})
}

// rotationStep changes the locked CA and returns the changed row and the
// audit data beyond purpose and generation.
type rotationStep func(st Store, locked CA) (dbq.OrgCa, map[string]any, error)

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
		data["purpose"], data["generation"] = purpose, ca.Generation
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: action,
			TargetType: "org_ca", TargetID: purpose, IP: clientip.From(ctx), Data: data,
		})
	})
	return ca, err
}
