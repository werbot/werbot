package export

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// ErrKeyUnavailable is the ErrSecret of a key that the database did not give:
// the secret itself may be fine, the same call may work later.
var ErrKeyUnavailable = fmt.Errorf("%w: the data key of the organization could not be read", ErrSecret)

// OpenSecret is the opened sealed secret of row of org, nil for none; a failure
// is ErrSecret with its reason.
//
// A run and an update of the sink call it inside their transaction. That is
// safe: the keys have connections of their own, and opening creates no key.
func OpenSecret(ctx context.Context, keys *orgkey.Keys, org uuid.UUID, row dbq.GetSinkForExportRow) ([]byte, error) {
	if row.SecretCiphertext == nil {
		return nil, nil
	}
	if row.KeyID == nil {
		return nil, ErrSecret
	}
	plain, err := keys.Open(ctx, org, row.SecretCiphertext, *row.KeyID)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.WarnContext(ctx, "audit sink secret cannot be opened", "org_id", org, "sink", row.ID, "err", err)
		}
		return nil, secretErr(err)
	}
	return plain, nil
}

// secretErr is ErrSecret with the reason in fixed words: it becomes the
// sink's last error, which its admins read.
func secretErr(err error) error {
	switch {
	case errors.Is(err, orgkey.ErrNoKey):
		return fmt.Errorf("%w: the organization has no data key", ErrSecret)
	case errors.Is(err, secretbox.ErrUnknownKey):
		return fmt.Errorf("%w: it was encrypted with a key this server does not have", ErrSecret)
	case orgkey.Unavailable(err):
		return ErrKeyUnavailable
	}
	return ErrSecret
}
