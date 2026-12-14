package sdk

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Errors of Credentials.Replace.
var (
	ErrCredentialChanged = errors.New("sdk: credential changed")
	ErrInvalidCredential = errors.New("sdk: credential is not a stored password")
)

// CredentialInfo describes a stored credential without its value. Version
// is the later of the credential's and its resource's last change, in
// microseconds: the version GatewayHost.Credential returns.
type CredentialInfo struct {
	ID             uuid.UUID
	Kind, Username string
	Version        int64
	Ref            bool // a secret store reference, not a stored value
}

// Credentials reads and replaces the credentials of the resources of a
// gateway's pool for a module. Only the core implements Credentials: a minor
// release may add methods to it.
type Credentials interface {
	// Info describes the credential in slot of a resource of gw's pool;
	// another pool's resource or no credential is ErrNotFound.
	Info(ctx context.Context, gw GatewayCaller, resourceID uuid.UUID, slot string) (CredentialInfo, error)
	// Replace stores value as the new password of the primary slot of a
	// resource of gw's pool in tx, if its version is still version (else
	// ErrCredentialChanged); a slot other than primary, a kind other than
	// password or a reference is ErrInvalidCredential. The snapshots are
	// rebuilt after the commit; the module writes the audit event.
	Replace(ctx context.Context, tx pgx.Tx, gw GatewayCaller, resourceID uuid.UUID, slot string, value []byte, version int64) error
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
