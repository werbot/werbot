package sdk

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// IdPInfo is an enabled identity provider of a connector on the login page;
// Password marks a provider that signs in with a login and password form.
type IdPInfo struct { //nolint:revive // name fixed by contract
	ID       uuid.UUID
	Name     string
	Kind     string
	Password bool
}

// RecheckResult is the current state of a linked user at the identity
// provider: an inactive user loses its sessions; Groups feed the mapping.
type RecheckResult struct {
	Active bool
	Groups []string
}

// ExternalLink is a user linked to subject of the identity provider of Ref.
type ExternalLink struct {
	Ref     IdPRef
	UserID  uuid.UUID
	Subject string
}

// AuthConnector is an external login kind a module adds with
// Host.AddAuthConnector. The core answers for it only while the license has
// Feature: without it List and StaleLinks return nothing, Begin, Finish and
// Password a permission error and Recheck ErrNotSupported, and the connector
// is not called. For an organization whose plan lacks Feature, List is not
// called, StaleLinks loses its links, and Finish (a permission error) and
// Password (ErrInvalidCredentials, as for a wrong password) are refused after
// the connector answered: only its IdPRef.OrgID names the organization.
// Begin and Recheck name none and follow the license alone.
type AuthConnector interface {
	// Kind is the connector's name in URLs: ^[a-z][a-z0-9_]{0,31}$, not
	// "oidc" or "password".
	Kind() string
	// Feature is the license feature of the connector, one of its module's.
	Feature() Feature
	// List returns the enabled identity providers of orgID.
	List(ctx context.Context, orgID uuid.UUID) ([]IdPInfo, error)
	// Begin redirects the browser to the identity provider idpID, or
	// returns ErrNotSupported.
	Begin(ctx context.Context, idpID uuid.UUID, w http.ResponseWriter, r *http.Request) error
	// Finish checks the identity provider's answer r and returns the user
	// it vouched for.
	Finish(ctx context.Context, r *http.Request) (IdPRef, ExternalIdentity, error)
	// Password checks login and password at the identity provider idpID,
	// or returns ErrNotSupported. An unknown or disabled idpID is
	// ErrNotFound: the core then asks the next connector.
	Password(ctx context.Context, idpID uuid.UUID, login, password string) (IdPRef, ExternalIdentity, error)
	// Recheck returns the current state of subject at idpID. The core calls it for
	// up to 4 subjects of an idpID at once.
	Recheck(ctx context.Context, idpID uuid.UUID, subject string) (RecheckResult, error)
	// StaleLinks claims at most limit links checked longer than olderThan
	// ago, oldest first: it marks them checked now (FOR UPDATE SKIP LOCKED),
	// so a failing Recheck does not hand them out again before olderThan.
	StaleLinks(ctx context.Context, olderThan time.Duration, limit int) ([]ExternalLink, error)
}

// LinkReleaser is an optional part of an AuthConnector with StaleLinks: the
// core type-asserts it. ReleaseLink makes the claimed link of subject at idpID
// due again, so the next StaleLinks returns it. The core calls it when the
// database was too busy to apply the answer of Recheck, and for a link that it
// did not ask for, several of them at once; without it a user whom
// the identity provider reports inactive stays enabled for olderThan longer.
type LinkReleaser interface {
	ReleaseLink(ctx context.Context, idpID uuid.UUID, subject string) error
}
