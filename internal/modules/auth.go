package modules

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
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

func (m *module) WebURL() string { return m.host.cfg.WebURL }

// licensedConnector calls its connector only while the license enforces the
// connector's feature, and passes on only what is of an organization whose
// grant does; both are read on every call. Begin, Finish, Password and Recheck
// name no organization, so the connector is called before the grant is known;
// Finish and Password then drop the identity. No call but ListProviders holds a transaction.
//
// Begin, Finish and Password get no principal: a sign-in does not depend on who
// the browser is signed in as, so the connector may open the secrets of another
// organization (Host.OpenOrg).
//
// Password refuses a right password as the connector refuses a wrong one, so
// that the form confirms no password; only the log tells the difference.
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

// granted is licensed for orgID.
func (c licensedConnector) granted(ctx context.Context, orgID uuid.UUID) bool {
	return c.m.Grant(ctx, orgID, c.Feature()).Enforce
}

// identified is the answer of Finish or Password, refused when the
// organization that would sign the user in lacks the feature.
func (c licensedConnector) identified(ctx context.Context, ref sdk.IdPRef, id sdk.ExternalIdentity, err error) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	if err == nil && !c.granted(ctx, ref.OrgID) {
		err = errConnectorNotLicensed
	}
	if err != nil {
		return sdk.IdPRef{}, sdk.ExternalIdentity{}, err
	}
	return ref, id, nil
}

func (c licensedConnector) List(ctx context.Context, orgID uuid.UUID) ([]sdk.IdPInfo, error) {
	if !c.granted(ctx, orgID) {
		return nil, nil
	}
	return c.AuthConnector.List(ctx, orgID)
}

// ListProviders implements sdk.ProviderLister, in a transaction of the caller. A connector
// without it is sdk.ErrNotSupported. The plan comes last, for its source may take 2 s: it
// is asked only where it decides.
func (c licensedConnector) ListProviders(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (infos []sdk.IdPInfo, err error) {
	if !c.licensed() {
		return nil, nil
	}
	l, ok := c.AuthConnector.(sdk.ProviderLister)
	if ok {
		if infos, err = l.ListProviders(ctx, tx, orgID); err != nil || len(infos) == 0 {
			return nil, err
		}
	}
	if !c.granted(ctx, orgID) {
		return nil, nil
	}
	if !ok {
		return nil, sdk.ErrNotSupported
	}
	return infos, nil
}

func (c licensedConnector) Begin(ctx context.Context, idpID uuid.UUID, w http.ResponseWriter, r *http.Request) error {
	if !c.licensed() {
		return errConnectorNotLicensed
	}
	return c.AuthConnector.Begin(principal.Without(ctx), idpID, w, r.WithContext(principal.Without(r.Context())))
}

func (c licensedConnector) Finish(ctx context.Context, r *http.Request) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	if !c.licensed() {
		return sdk.IdPRef{}, sdk.ExternalIdentity{}, errConnectorNotLicensed
	}
	ref, id, err := c.AuthConnector.Finish(principal.Without(ctx), r.WithContext(principal.Without(r.Context())))
	return c.identified(ctx, ref, id, err)
}

func (c licensedConnector) Password(ctx context.Context, idpID uuid.UUID, login, password string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	if !c.licensed() {
		return sdk.IdPRef{}, sdk.ExternalIdentity{}, errConnectorNotLicensed
	}
	ref, id, err := c.AuthConnector.Password(principal.Without(ctx), idpID, login, password)
	orgID := ref.OrgID
	ref, id, err = c.identified(ctx, ref, id, err)
	if errors.Is(err, errConnectorNotLicensed) {
		c.m.logger.WarnContext(ctx, "external login refused: feature not licensed", "kind", c.Kind(), "org_id", orgID)
		err = sdk.ErrInvalidCredentials
	}
	return ref, id, err
}

func (c licensedConnector) Recheck(ctx context.Context, idpID uuid.UUID, subject string) (sdk.RecheckResult, error) {
	if !c.licensed() {
		return sdk.RecheckResult{}, sdk.ErrNotSupported
	}
	return c.AuthConnector.Recheck(ctx, idpID, subject)
}

// ReleaseLink implements sdk.LinkReleaser: embedding sdk.AuthConnector hides an optional
// part of the connector. One without it checks the link again when it is stale.
func (c licensedConnector) ReleaseLink(ctx context.Context, idpID uuid.UUID, subject string) error {
	if r, ok := c.AuthConnector.(sdk.LinkReleaser); ok {
		return r.ReleaseLink(ctx, idpID, subject)
	}
	return nil
}

// staleTries is how many times in a row StaleLinks asks the connector for more when no
// organization of the links it got has the feature: the next ones may have it.
const staleTries = 10

func (c licensedConnector) StaleLinks(ctx context.Context, olderThan time.Duration, limit int) (links []sdk.ExternalLink, err error) {
	for try := 0; try < staleTries && c.licensed(); try++ {
		links, err = c.AuthConnector.StaleLinks(ctx, olderThan, limit)
		got := len(links)
		// ponytail: a source that hangs costs 2 s per organization with a cold
		// plan; the links left when ctx ends wait for the next window.
		links = slices.DeleteFunc(links, func(l sdk.ExternalLink) bool { return ctx.Err() != nil || !c.granted(ctx, l.Ref.OrgID) })
		if err != nil || got == 0 || len(links) > 0 || ctx.Err() != nil {
			break
		}
	}
	return links, err
}
