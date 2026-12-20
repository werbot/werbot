package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// OAuthKeyGrace is how long tokens of the previous AS key stay valid after
// the next one signs: the longest token it signs (an assertion, 900 s;
// access tokens 10 m, workload JWTs 5 m).
const OAuthKeyGrace = 15 * time.Minute

var (
	errRotating    = fmt.Errorf("rotation already in progress: %w", apperr.ErrFailedPrecondition)
	errNotRotating = fmt.Errorf("no rotation in progress: %w", apperr.ErrFailedPrecondition)
	errStillValid  = fmt.Errorf("tokens signed by the previous key are still valid: %w", apperr.ErrFailedPrecondition)
	errOtherOrg    = fmt.Errorf("the AS key is in a key store of another organization: %w", apperr.ErrFailedPrecondition)
)

// NewKey is the next AS key: built in (Ciphertext, KeyID sealed by Box) or
// in a key store (KeyStore, KeyRef of OrgID's store), with its public key.
type NewKey struct {
	Ciphertext       []byte
	KeyID            string
	KeyStore, KeyRef string
	OrgID            *uuid.UUID
	Public           *ecdsa.PublicKey
}

// GenerateKey makes a built-in ES256 key sealed by box.
func GenerateKey(box *secretbox.Box) (NewKey, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		return NewKey{}, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return NewKey{}, err
	}
	ct, keyID, err := box.Seal(der)
	if err != nil {
		return NewKey{}, err
	}
	return NewKey{Ciphertext: ct, KeyID: keyID, Public: &priv.PublicKey}, nil
}

// KeyState is the AS key as instance admins see it: public keys and where they are.
type KeyState struct {
	Generation               int
	PublicJWK, NextPublicJWK json.RawMessage
	KeyStore, NextKeyStore   string // "": built in
	RotationState            string
	RotationStartedAt        *time.Time
}

func toKeyState(row dbq.OauthSigningKey) KeyState {
	st := KeyState{Generation: int(row.Generation), PublicJWK: row.PublicJwk, RotationState: row.RotationState,
		RotationStartedAt: row.RotationStartedAt}
	if row.NextPublicJwk != nil {
		st.NextPublicJWK = row.NextPublicJwk
	}
	if row.KeyStore != nil {
		st.KeyStore = *row.KeyStore
	}
	if row.NextKeyStore != nil {
		st.NextKeyStore = *row.NextKeyStore
	}
	return st
}

// ReadState reads the AS key.
func ReadState(ctx context.Context, pool *pgxpool.Pool) (KeyState, error) {
	var row dbq.OauthSigningKey
	err := dbx.System(ctx, pool, dbx.ReasonBootstrap, func(tx pgx.Tx) (err error) {
		row, err = dbq.New(tx).GetSigningKey(ctx)
		return err
	})
	if err != nil {
		return KeyState{}, fmt.Errorf("oauth key: %w", err)
	}
	return toKeyState(row), nil
}

// StartRotation adds k as the next AS key in tx: the JWKS serves both keys
// at once, k signs RotationSettle after now. The CryptoKey is not touched.
// ponytail: one org_id per row, so both keys of a rotation through key
// stores are in one organization's stores; stores of several organizations
// need a column per key.
func StartRotation(ctx context.Context, tx pgx.Tx, k NewKey, now time.Time) (KeyState, error) {
	q := dbq.New(tx)
	row, err := q.LockSigningKey(ctx)
	if err != nil {
		return KeyState{}, err
	}
	if row.RotationState == "rotating" {
		return KeyState{}, errRotating
	}
	if row.KeyRef != nil && k.OrgID != nil && *row.OrgID != *k.OrgID {
		return KeyState{}, errOtherOrg
	}
	arg, err := nextKeyParams(k, now)
	if err != nil {
		return KeyState{}, err
	}
	if row, err = q.StartSigningKeyRotation(ctx, arg); err != nil {
		return KeyState{}, err
	}
	return toKeyState(row), q.NotifySigningKeyChanged(ctx, pgnotify.OAuthKeyChanged)
}

// nextKeyParams are the next_* columns of k, started at now.
func nextKeyParams(k NewKey, now time.Time) (dbq.StartSigningKeyRotationParams, error) {
	id, err := thumbprint(k.Public)
	if err != nil {
		return dbq.StartSigningKeyRotationParams{}, err
	}
	jwk, err := (&jose.JSONWebKey{Key: k.Public, KeyID: id, Algorithm: string(jose.ES256), Use: "sig"}).MarshalJSON()
	if err != nil {
		return dbq.StartSigningKeyRotationParams{}, err
	}
	arg := dbq.StartSigningKeyRotationParams{NextPublicJwk: jwk, StartedAt: now}
	if k.KeyRef == "" {
		arg.NextCiphertext, arg.NextKeyID = k.Ciphertext, &k.KeyID
	} else {
		arg.NextKeyStore, arg.NextKeyRef, arg.OrgID = &k.KeyStore, &k.KeyRef, k.OrgID
	}
	return arg, nil
}

// FinishRotation makes the next AS key the current one in tx. Without force
// it waits until tokens of the previous key expired: RotationSettle +
// OAuthKeyGrace after the start.
func FinishRotation(ctx context.Context, tx pgx.Tx, force bool, now time.Time) (KeyState, error) {
	q := dbq.New(tx)
	row, err := q.LockSigningKey(ctx)
	if err != nil {
		return KeyState{}, err
	}
	if row.RotationStartedAt == nil {
		return KeyState{}, errNotRotating
	}
	if !force && now.Before(row.RotationStartedAt.Add(RotationSettle+OAuthKeyGrace)) {
		return KeyState{}, errStillValid
	}
	if row, err = q.FinishSigningKeyRotation(ctx); err != nil {
		return KeyState{}, err
	}
	return toKeyState(row), q.NotifySigningKeyChanged(ctx, pgnotify.OAuthKeyChanged)
}
