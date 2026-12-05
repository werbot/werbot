package modules

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// AddAuthConnector registers c behind the grant of its feature.
func (m *module) AddAuthConnector(c sdk.AuthConnector) {
	m.mustInit("AddAuthConnector")
	if !slices.Contains(m.m.Features, c.Feature()) {
		panic(fmt.Sprintf("sdk: auth connector feature %q not in module %q", c.Feature(), m.m.Name))
	}
	if err := m.host.cfg.Connectors.Add(licensedConnector{AuthConnector: c, m: m}); err != nil {
		panic(err.Error())
	}
}

func (m *module) Identity() sdk.Identity { return m.host.cfg.Identity }

func (m *module) WebURL() string { return m.host.cfg.WebURL }

// licensedConnector calls its connector only while the connector's feature
// is enforced; the grant is read on every call.
type licensedConnector struct {
	sdk.AuthConnector
	m *module
}

// errConnectorNotLicensed is apperr.ErrPermissionDenied with the text of the
// module guard, "feature not licensed", as clients read it.
var errConnectorNotLicensed error = notLicensedError{}

type notLicensedError struct{}

func (notLicensedError) Error() string        { return errNotLicensed.Error() }
func (notLicensedError) Is(target error) bool { return target == apperr.ErrPermissionDenied }

func (c licensedConnector) licensed() bool { return c.m.License(c.Feature()).Enforce }

func (c licensedConnector) List(ctx context.Context, orgID uuid.UUID) ([]sdk.IdPInfo, error) {
	if !c.licensed() {
		return nil, nil
	}
	return c.AuthConnector.List(ctx, orgID)
}

func (c licensedConnector) Begin(ctx context.Context, idpID uuid.UUID, w http.ResponseWriter, r *http.Request) error {
	if !c.licensed() {
		return errConnectorNotLicensed
	}
	return c.AuthConnector.Begin(ctx, idpID, w, r)
}

func (c licensedConnector) Finish(ctx context.Context, r *http.Request) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	if !c.licensed() {
		return sdk.IdPRef{}, sdk.ExternalIdentity{}, errConnectorNotLicensed
	}
	return c.AuthConnector.Finish(ctx, r)
}

func (c licensedConnector) Password(ctx context.Context, idpID uuid.UUID, login, password string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	if !c.licensed() {
		return sdk.IdPRef{}, sdk.ExternalIdentity{}, errConnectorNotLicensed
	}
	return c.AuthConnector.Password(ctx, idpID, login, password)
}

func (c licensedConnector) Recheck(ctx context.Context, idpID uuid.UUID, subject string) (sdk.RecheckResult, error) {
	if !c.licensed() {
		return sdk.RecheckResult{}, sdk.ErrNotSupported
	}
	return c.AuthConnector.Recheck(ctx, idpID, subject)
}

func (c licensedConnector) StaleLinks(ctx context.Context, olderThan time.Duration, limit int) ([]sdk.ExternalLink, error) {
	if !c.licensed() {
		return nil, nil
	}
	return c.AuthConnector.StaleLinks(ctx, olderThan, limit)
}
