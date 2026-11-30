package credential

import (
	"context"
	"time"

	"github.com/werbot/werbot/internal/credential/dbq"
)

// Store is the persistence the use cases need.
type Store interface {
	UpsertCredential(ctx context.Context, arg dbq.UpsertCredentialParams) (int64, error)
	DeleteCredential(ctx context.Context, arg dbq.DeleteCredentialParams) (int64, error)
	GetCredential(ctx context.Context, arg dbq.GetCredentialParams) (dbq.GetCredentialRow, error)
	ListCredentialKinds(ctx context.Context, arg dbq.ListCredentialKindsParams) ([]dbq.ListCredentialKindsRow, error)
	SetAgentReadonlyStatus(ctx context.Context, arg dbq.SetAgentReadonlyStatusParams) error
	UpsertUpstreamToken(ctx context.Context, arg dbq.UpsertUpstreamTokenParams) (time.Time, error)
	GetUpstreamToken(ctx context.Context, arg dbq.GetUpstreamTokenParams) (dbq.GetUpstreamTokenRow, error)
	LockUpstreamToken(ctx context.Context, arg dbq.LockUpstreamTokenParams) (dbq.LockUpstreamTokenRow, error)
	DeleteUpstreamToken(ctx context.Context, arg dbq.DeleteUpstreamTokenParams) (int64, error)
	ListUpstreamTokens(ctx context.Context, arg dbq.ListUpstreamTokensParams) ([]dbq.ListUpstreamTokensRow, error)
}
