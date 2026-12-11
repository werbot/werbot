//go:build !windows

package main

import (
	"context"
	"crypto"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/recordings"
)

// compat38 uses the hooks of stage 38: a key store kind, the check whether
// keys live in it, a recording lock hook and the recording store.
func init() {
	sdk.Register(sdk.Module{Name: "compat38", Features: []sdk.Feature{sdk.FeatureKMS}, Init: initServer38})
}

func initServer38(ctx context.Context, h sdk.Host) error {
	h.AddKeyStore(keyStore{})
	_, _ = h.KeyStoreInUse(ctx, uuid.Nil, keyStore{}.Kind())
	h.AddRecordingLock(lockHook{})
	s := h.Recordings()
	_, _ = s.Kind(), recordings.ModeGovernance
	_, _ = s.LockConfig(ctx)
	_ = s.Retain(ctx, recordings.Object{}, recordings.ModeCompliance, time.Time{})
	_ = s.LegalHold(ctx, recordings.Object{}, false)
	_, _ = s.Find(ctx, uuid.Nil, recordings.Filter{})
	return nil
}

// lockHook locks and holds nothing.
type lockHook struct{}

func (lockHook) OnFinish(context.Context, recordings.Recording) (time.Time, error) {
	return time.Time{}, recordings.ErrLockUnsupported
}
func (lockHook) Held(context.Context, recordings.Recording) (bool, error) { return false, nil }
func (lockHook) HoldWindows(context.Context) ([]recordings.Window, error) {
	return []recordings.Window{{}}, nil
}

var _ = recordings.LockConfig{}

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
