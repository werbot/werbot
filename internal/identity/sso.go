package identity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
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

// Connector returns the module connector of kind.
func (s *Service) Connector(kind string) (sdk.AuthConnector, bool) { return s.cfg.Connectors.Get(kind) }

// LoginExternal checks login and password at the form identity provider
// idpID of a licensed connector, in whatever organization it is, and signs the
// user in as ExternalLogin does: a user with a second factor gets an MFAToken
// instead of a session. The rate limits of Login count the attempt first, with
// the login lower-cased in place of the email. A refused login, password or
// user is errInvalidCredentials for every reason the connector has. A connector
// that fails is logged by reason (never the login or password) and the next one
// is asked; errProviderUnavailable when none of them has the provider.
func (s *Service) LoginExternal(ctx context.Context, idpID uuid.UUID, login, password, userAgent string) (LoginResult, error) {
	if err := s.limitLogin(ctx, strings.ToLower(login)); err != nil {
		return LoginResult{}, err
	}
	var failed error
	for _, c := range s.cfg.Connectors.All() {
		ref, id, err := c.Password(ctx, idpID, login, password)
		switch {
		case err == nil:
			ref.Kind, ref.Password = c.Kind(), true
			return s.ExternalLogin(ctx, ref, id, userAgent)
		case errors.Is(err, sdk.ErrInvalidCredentials):
			return LoginResult{}, errInvalidCredentials
		case !notItsProvider(err): // the provider may still be the next connector's
			s.logger().Warn("external login failed", "kind", c.Kind(), "idp_id", idpID, "err", err)
			failed = errProviderUnavailable
		}
	}
	return LoginResult{}, cmp.Or(failed, errProviderNotFound)
}

// notItsProvider reports whether err of AuthConnector.Password says that the
// connector has no such form provider: it has no password logins, the provider
// is unknown or disabled, or the connector is not licensed.
func notItsProvider(err error) bool {
	return errors.Is(err, sdk.ErrNotSupported) || errors.Is(err, sdk.ErrNotFound) || errors.Is(err, apperr.ErrPermissionDenied)
}

func (s *Service) logger() *slog.Logger { return cmp.Or(s.cfg.Logger, slog.Default()) }
