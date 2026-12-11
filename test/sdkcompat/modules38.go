//go:build !windows

package main

import (
	"context"
	"crypto"
	"errors"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// compat38 uses the key store hooks of stage 38: a key store kind and the
// check whether keys live in it.
func init() {
	sdk.Register(sdk.Module{Name: "compat38", Features: []sdk.Feature{sdk.FeatureKMS}, Init: initServer38})
}

func initServer38(ctx context.Context, h sdk.Host) error {
	h.AddKeyStore(keyStore{})
	_, _ = h.KeyStoreInUse(ctx, uuid.Nil, keyStore{}.Kind())
	return nil
}

// keyStore holds no key.
type keyStore struct{}

func (keyStore) Kind() string         { return "compat_kms" }
func (keyStore) Feature() sdk.Feature { return sdk.FeatureKMS }

func (keyStore) Create(context.Context, uuid.UUID, string) (string, crypto.PublicKey, error) {
	return "", nil, errors.New("compat: no keys")
}

func (keyStore) Signer(context.Context, uuid.UUID, string) (crypto.Signer, error) {
	return nil, errors.New("compat: no keys")
}

var _ = sdk.KeySignTimeout
