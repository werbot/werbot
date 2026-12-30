package identity

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/sdk"
)

// formConnectorFake is an AuthConnector of kind listing idps in every
// organization, or failing with listErr. For an id of idps Password answers
// with password and counts the calls; password nil: redirect logins only.
type formConnectorFake struct {
	kind     string
	idps     []sdk.IdPInfo
	listErr  error
	password func(login, password string) (IdPRef, ExternalIdentity, error)
	calls    int
}

func (f *formConnectorFake) Kind() string         { return f.kind }
func (f *formConnectorFake) Feature() sdk.Feature { return sdk.FeatureLDAP }
func (f *formConnectorFake) List(context.Context, uuid.UUID) ([]sdk.IdPInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.idps, nil
}
func (f *formConnectorFake) Begin(context.Context, uuid.UUID, http.ResponseWriter, *http.Request) error {
	return sdk.ErrNotSupported
}
func (f *formConnectorFake) Finish(context.Context, *http.Request) (IdPRef, ExternalIdentity, error) {
	return IdPRef{}, ExternalIdentity{}, sdk.ErrNotSupported
}
func (f *formConnectorFake) Password(_ context.Context, id uuid.UUID, login, password string) (IdPRef, ExternalIdentity, error) {
	if f.password == nil {
		return IdPRef{}, ExternalIdentity{}, sdk.ErrNotSupported
	}
	if !slices.ContainsFunc(f.idps, func(i sdk.IdPInfo) bool { return i.ID == id }) {
		return IdPRef{}, ExternalIdentity{}, sdk.ErrNotFound
	}
	f.calls++
	return f.password(login, password)
}
func (f *formConnectorFake) Recheck(context.Context, uuid.UUID, string) (sdk.RecheckResult, error) {
	return sdk.RecheckResult{}, sdk.ErrNotSupported
}
func (f *formConnectorFake) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	return nil, nil
}

// directory is an ldap form connector of the IdP idpID in orgID: the login
// "alice" with testPassword is alice@example.com (verified), "nobody" with
// testPassword a directory user without a Werbot account; anything else is
// refused.
func directory(orgID, idpID uuid.UUID) *formConnectorFake {
	ref := IdPRef{OrgID: orgID, IdPID: idpID, Kind: "oidc",
		Lookup: func(context.Context, string) (uuid.UUID, bool, error) { return uuid.Nil, false, nil },
		Link:   func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }}
	return &formConnectorFake{kind: "ldap", idps: []sdk.IdPInfo{{ID: idpID, Name: "Directory", Password: true}},
		password: func(login, password string) (IdPRef, ExternalIdentity, error) {
			if password != testPassword || (login != "alice" && login != "nobody") {
				return IdPRef{}, ExternalIdentity{}, fmt.Errorf("ldap: bind %s: %w", login, sdk.ErrInvalidCredentials)
			}
			return ref, externalIn("dn:"+login, login+"@example.com"), nil
		}}
}

// newConnectorService is newTestService with conns registered, an
// organization with the member alice and the AuthService client of it.
func newConnectorService(t *testing.T, conns ...func(org uuid.UUID) sdk.AuthConnector) (*Service, werbotv1connect.AuthServiceClient, uuid.UUID) {
	t.Helper()
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "alice", "member")
	for _, c := range conns {
		require.NoError(t, svc.cfg.Connectors.Add(c(org)))
	}
	return svc, newAuthClient(t, svc), org
}
