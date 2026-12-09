package credential

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// Info describes the credential in slot of a resource of the pool poolID:
// its version is the later of the credential's and the resource's
// updated_at in microseconds (the version of GetProbeCredential). A resource
// of another pool or organization, or no credential, is ErrNotFound.
func (s *Service) Info(ctx context.Context, orgID, poolID, resourceID uuid.UUID, slot string) (sdk.CredentialInfo, error) {
	if err := checkSlot(slot); err != nil {
		return sdk.CredentialInfo{}, err
	}
	var row dbq.GetCredentialInfoRow
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = newStore(r).GetCredentialInfo(ctx, dbq.GetCredentialInfoParams{OrgID: orgID, ResourceID: resourceID, Slot: slot, GatewayID: poolID})
		return err
	})
	if err != nil {
		return sdk.CredentialInfo{}, notFound(err)
	}
	return infoOf(row), nil
}

func infoOf(r dbq.GetCredentialInfoRow) sdk.CredentialInfo {
	return sdk.CredentialInfo{ID: r.ID, Kind: r.Kind, Username: r.Username, Version: r.VersionAt.UnixMicro(), Ref: r.HasRef}
}

// Replace stores value, sealed, as the password of the primary slot of a
// resource of the pool poolID in tx, if the credential's version (Info) is
// still version; the credential trigger notifies the organization's
// snapshots in tx (00421). Another
// slot, another kind or a reference is sdk.ErrInvalidCredential, a changed
// version sdk.ErrCredentialChanged. It leaves the agent check status alone
// and writes no audit event: the module that replaces does.
func (s *Service) Replace(ctx context.Context, tx pgx.Tx, orgID, poolID, resourceID uuid.UUID, slot string, value []byte, version int64) error {
	if slot != SlotPrimary {
		return sdk.ErrInvalidCredential
	}
	if err := validate(connector.CredentialPassword, value); err != nil {
		return err
	}
	st := newStore(tx)
	row, err := st.LockCredentialInfo(ctx, dbq.LockCredentialInfoParams{OrgID: orgID, ResourceID: resourceID, Slot: slot, GatewayID: poolID})
	if err != nil {
		return notFound(err)
	}
	switch info := infoOf(dbq.GetCredentialInfoRow(row)); {
	case info.Kind != string(connector.CredentialPassword) || info.Ref:
		return sdk.ErrInvalidCredential
	case info.Version != version:
		return sdk.ErrCredentialChanged
	}
	sealed, keyID, err := s.box.Seal(value)
	if err != nil {
		return fmt.Errorf("credential: seal: %w", err)
	}
	return st.ReplaceCredentialValue(ctx, dbq.ReplaceCredentialValueParams{Ciphertext: sealed, KeyID: &keyID, ID: row.ID, OrgID: orgID})
}
