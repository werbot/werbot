package credential

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/credential/dbq"
)

// Store is the persistence the use cases need.
type Store interface {
	UpsertCredential(ctx context.Context, arg dbq.UpsertCredentialParams) (int64, error)
	DeleteCredential(ctx context.Context, arg dbq.DeleteCredentialParams) (int64, error)
	GetCredential(ctx context.Context, arg dbq.GetCredentialParams) (dbq.GetCredentialRow, error)
	ListCredentialKinds(ctx context.Context, arg dbq.ListCredentialKindsParams) ([]dbq.ListCredentialKindsRow, error)
	SetAgentReadonlyStatus(ctx context.Context, arg dbq.SetAgentReadonlyStatusParams) error
	ListCredentialRefs(ctx context.Context, arg dbq.ListCredentialRefsParams) ([]dbq.ListCredentialRefsRow, error)
	ListCredentialAdmins(ctx context.Context, arg dbq.ListCredentialAdminsParams) ([]dbq.ListCredentialAdminsRow, error)
	GetResourceType(ctx context.Context, arg dbq.GetResourceTypeParams) (string, error)
	GetCredentialInfo(ctx context.Context, arg dbq.GetCredentialInfoParams) (dbq.GetCredentialInfoRow, error)
	LockCredentialInfo(ctx context.Context, arg dbq.LockCredentialInfoParams) (dbq.LockCredentialInfoRow, error)
	ReplaceCredentialValue(ctx context.Context, arg dbq.ReplaceCredentialValueParams) error
	GetResourcePool(ctx context.Context, arg dbq.GetResourcePoolParams) (*uuid.UUID, error)
	ShareRefStore(ctx context.Context, arg dbq.ShareRefStoreParams) (dbq.ShareRefStoreRow, error)
	ListSecretStores(ctx context.Context, arg dbq.ListSecretStoresParams) ([]dbq.ListSecretStoresRow, error)
	CountOrgPools(ctx context.Context, arg dbq.CountOrgPoolsParams) (int64, error)
	CreateSecretStore(ctx context.Context, arg dbq.CreateSecretStoreParams) (uuid.UUID, error)
	LockSecretStore(ctx context.Context, arg dbq.LockSecretStoreParams) (dbq.LockSecretStoreRow, error)
	UpdateSecretStore(ctx context.Context, arg dbq.UpdateSecretStoreParams) error
	SecretStoreInUse(ctx context.Context, arg dbq.SecretStoreInUseParams) (bool, error)
	DeleteSecretStore(ctx context.Context, arg dbq.DeleteSecretStoreParams) error
	ListPoolSecretStores(ctx context.Context, arg dbq.ListPoolSecretStoresParams) ([]dbq.ListPoolSecretStoresRow, error)
	GetPoolSecretStore(ctx context.Context, arg dbq.GetPoolSecretStoreParams) (dbq.GetPoolSecretStoreRow, error)
	GetWorkloadCA(ctx context.Context, orgID uuid.UUID) (dbq.GetWorkloadCARow, error)
	InsertWorkloadCA(ctx context.Context, arg dbq.InsertWorkloadCAParams) (int64, error)
	UpsertUpstreamToken(ctx context.Context, arg dbq.UpsertUpstreamTokenParams) (time.Time, error)
	GetUpstreamToken(ctx context.Context, arg dbq.GetUpstreamTokenParams) (dbq.GetUpstreamTokenRow, error)
	LockUpstreamToken(ctx context.Context, arg dbq.LockUpstreamTokenParams) (dbq.LockUpstreamTokenRow, error)
	DeleteUpstreamToken(ctx context.Context, arg dbq.DeleteUpstreamTokenParams) (int64, error)
	ListUpstreamTokens(ctx context.Context, arg dbq.ListUpstreamTokensParams) ([]dbq.ListUpstreamTokensRow, error)
}
