package identity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

var (
	// errProviderNotFound answers LoginExternal for an id that is no enabled form
	// identity provider of a licensed connector.
	errProviderNotFound = fmt.Errorf("identity provider not found: %w", apperr.ErrNotFound)
	// errProviderUnavailable answers LoginExternal when the identity provider
	// failed for any other reason than the credentials.
	errProviderUnavailable = fmt.Errorf("identity provider unavailable: %w", apperr.ErrUnavailable)
)

// connectorProvider is an identity provider of a module connector.
type connectorProvider struct {
	sdk.IdPInfo
	c sdk.AuthConnector
}

// Connector returns the module connector of kind.
func (s *Service) Connector(kind string) (sdk.AuthConnector, bool) { return s.cfg.Connectors.Get(kind) }

// LoginProviders lists the enabled identity providers of the installation for
// the login page: the OIDC ones (kind "oidc") and those of the licensed module
// connectors, sorted by name, then id.
func (s *Service) LoginProviders(ctx context.Context) ([]sdk.IdPInfo, error) {
	refs, err := s.IdentityProviders(ctx)
	if err != nil {
		return nil, err
	}
	idps, err := s.connectorProviders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]sdk.IdPInfo, 0, len(refs)+len(idps))
	for _, r := range refs {
		out = append(out, sdk.IdPInfo{ID: r.ID, Name: r.Name, Kind: "oidc"})
	}
	for _, p := range idps {
		out = append(out, p.IdPInfo)
	}
	slices.SortFunc(out, func(a, b sdk.IdPInfo) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID.String(), b.ID.String()))
	})
	return out, nil
}

// connectorProviders lists the identity providers of every connector in every
// organization; Kind is the connector's, whatever List answered. A connector
// whose List fails is logged and skipped for that organization: the others
// and the OIDC providers stay usable.
func (s *Service) connectorProviders(ctx context.Context) ([]connectorProvider, error) {
	all := s.cfg.Connectors.All()
	if len(all) == 0 {
		return nil, nil
	}
	var orgs []uuid.UUID
	if err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		orgs, err = dbq.New(tx).ListOrganizationIDs(ctx)
		return err
	}); err != nil {
		return nil, err
	}
	var out []connectorProvider
	for _, c := range all {
		for _, org := range orgs {
			infos, err := c.List(ctx, org)
			if err != nil {
				s.logger().Warn("identity provider list failed", "kind", c.Kind(), "org_id", org, "err", err)
				continue
			}
			for _, i := range infos {
				i.Kind = c.Kind()
				out = append(out, connectorProvider{IdPInfo: i, c: c})
			}
		}
	}
	return out, nil
}

// LoginExternal checks login and password at the form identity provider
// idpID of a licensed connector and signs the user in as ExternalLogin does:
// a user with a second factor gets an MFAToken instead of a session. The
// rate limits of Login count the attempt first, with the login lower-cased
// in place of the email. A refused login, password or user is
// errInvalidCredentials for every reason the connector has.
func (s *Service) LoginExternal(ctx context.Context, idpID uuid.UUID, login, password, userAgent string) (LoginResult, error) {
	if err := s.limitLogin(ctx, strings.ToLower(login)); err != nil {
		return LoginResult{}, err
	}
	c, err := s.formConnector(ctx, idpID)
	if err != nil {
		return LoginResult{}, err
	}
	ref, id, err := c.Password(ctx, idpID, login, password)
	if err != nil {
		return LoginResult{}, s.passwordError(c.Kind(), idpID, err)
	}
	ref.Kind, ref.Password = c.Kind(), true
	return s.ExternalLogin(ctx, ref, id, userAgent)
}

// formConnector is the connector of the enabled form identity provider idpID.
func (s *Service) formConnector(ctx context.Context, idpID uuid.UUID) (sdk.AuthConnector, error) {
	idps, err := s.connectorProviders(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range idps {
		if p.ID == idpID && p.Password {
			return p.c, nil
		}
	}
	return nil, errProviderNotFound
}

// passwordError maps an error of AuthConnector.Password: refused credentials
// are errInvalidCredentials, a permission error (no license) stays, anything
// else is logged by reason (never the login or password) and answered as
// errProviderUnavailable.
func (s *Service) passwordError(kind string, idpID uuid.UUID, err error) error {
	switch {
	case errors.Is(err, sdk.ErrInvalidCredentials):
		return errInvalidCredentials
	case errors.Is(err, apperr.ErrPermissionDenied):
		return err
	}
	s.logger().Warn("external login failed", "kind", kind, "idp_id", idpID, "err", err)
	return errProviderUnavailable
}

func (s *Service) logger() *slog.Logger { return cmp.Or(s.cfg.Logger, slog.Default()) }
