package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// CAPurposeOAuth names the installation's OAuth AS key among the CAs.
const CAPurposeOAuth = "oauth"

var errNotFirstOrgOwner = fmt.Errorf("only owners of the first organization manage the installation: %w", apperr.ErrPermissionDenied)

// RequireFirstOrgOwner refuses callers other than owners of the first
// organization, who manage the installation: the AS key signs for the whole
// installation (a key store key of it lives in that organization's stores),
// and the license covers it. The first organization is found among all of
// them, so the read runs as werbot_system.
func (s *Service) RequireFirstOrgOwner(ctx context.Context, p principal.Principal) error {
	if p.Role != principal.RoleOwner {
		return errNotFirstOrgOwner
	}
	var first bool
	err := dbx.System(ctx, s.pool, dbx.ReasonInstance, func(tx pgx.Tx) (err error) {
		first, err = newStore(tx).IsFirstOrganization(ctx, p.OrgID)
		return err
	})
	switch {
	case err != nil:
		return err
	case !first:
		return errNotFirstOrgOwner
	}
	return nil
}

// toOAuthCA is the AS key as a CA: its public keys are JWK JSON.
func toOAuthCA(k oauth.KeyState) CA {
	return CA{Purpose: CAPurposeOAuth, Generation: k.Generation, PublicKey: string(k.PublicJWK), NextPublicKey: string(k.NextPublicJWK),
		RotationState: k.RotationState, RotationStartedAt: k.RotationStartedAt, KeyStore: k.KeyStore, NextKeyStore: k.NextKeyStore}
}

// withOAuthCA appends the AS key to cas when p may manage it.
func (s *Service) withOAuthCA(ctx context.Context, p principal.Principal, cas []CA) ([]CA, error) {
	if err := s.RequireFirstOrgOwner(ctx, p); err != nil {
		if errors.Is(err, errNotFirstOrgOwner) {
			return cas, nil
		}
		return nil, err
	}
	k, err := oauth.ReadState(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	return append(cas, toOAuthCA(k)), nil
}

// startOAuthRotation makes the next AS key, built in or in the key store
// keyStore of p's organization, and starts its rotation.
func (s *Service) startOAuthRotation(ctx context.Context, p principal.Principal, keyStore string) (CA, error) {
	state, err := oauth.ReadState(ctx, s.pool)
	if err != nil {
		return CA{}, err
	}
	if state.RotationState == rotationRotating {
		return CA{}, errRotating
	}
	key, err := s.newOAuthKey(ctx, p, keyStore)
	if err != nil {
		return CA{}, err
	}
	ca, err := s.rotateOAuth(ctx, p, "ca.rotation.start", func(tx pgx.Tx) (oauth.KeyState, map[string]any, error) {
		k, err := oauth.StartRotation(ctx, tx, key, time.Now())
		return k, withKeyStore(map[string]any{}, keyStore), err
	})
	if key.KeyRef != "" {
		s.logOrphan(keyStore, &key.KeyRef, err)
	}
	return ca, err
}

// newOAuthKey makes the next AS key: built in when keyStore is "", else in
// the key store keyStore of p's organization.
func (s *Service) newOAuthKey(ctx context.Context, p principal.Principal, keyStore string) (oauth.NewKey, error) {
	if keyStore == "" {
		return oauth.GenerateKey(s.cfg.Box)
	}
	ref, pub, err := s.createStoreKey(ctx, p.OrgID, CAPurposeOAuth, keyStore)
	if err != nil {
		return oauth.NewKey{}, err
	}
	return oauth.NewKey{KeyStore: keyStore, KeyRef: ref, OrgID: &p.OrgID, Public: pub}, nil
}

// finishOAuthRotation makes the next AS key the current one.
func (s *Service) finishOAuthRotation(ctx context.Context, p principal.Principal, force bool) (CA, error) {
	return s.rotateOAuth(ctx, p, "ca.rotation.finish", func(tx pgx.Tx) (oauth.KeyState, map[string]any, error) {
		k, err := oauth.FinishRotation(ctx, tx, force, time.Now())
		return k, withKeyStore(map[string]any{"force": force}, k.KeyStore), err
	})
}

// rotateOAuth runs step on the AS key, an installation row written only as
// werbot_system, and audits action in p's organization, in one transaction.
func (s *Service) rotateOAuth(ctx context.Context, p principal.Principal, action string,
	step func(pgx.Tx) (oauth.KeyState, map[string]any, error)) (CA, error) {
	var ca CA
	err := dbx.System(ctx, s.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		k, data, err := step(tx)
		if err != nil {
			return err
		}
		ca = toOAuthCA(k)
		return auditRotation(ctx, tx, p, action, "oauth_signing_key", ca, data)
	})
	return ca, err
}
