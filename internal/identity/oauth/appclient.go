package oauth

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// An application client is the confidential OIDC client of one application
// resource: the application signs its users in through Werbot with it. Its
// secret is stored sealed and shown once, when it is made.

const (
	// ClientKindApp is an application client.
	ClientKindApp = "app"
	// AppClientPrefix starts the client_id of an application client.
	AppClientPrefix = "wapp_"
	// AppSecretPrefix starts its client_secret.
	AppSecretPrefix = "wsec_"
	// AppTokenTTL is the lifetime of an application's access and ID tokens.
	AppTokenTTL = 5 * time.Minute
	// MaxRedirectURIs caps the redirect URIs of one application client.
	MaxRedirectURIs = 10

	maxRedirectURILen = 2048
)

// App is an application as its client needs it: Origin is
// https://<slug>.<apps domain>, RedirectPath the path of the default redirect
// URI, PKCE the default rule of a new client.
type App struct {
	Origin, RedirectPath string
	PKCE                 bool
}

// Apps looks applications up for their clients (internal/app).
type Apps interface {
	// App is an application of the organization; a resource of another one is
	// ErrNotFound, one that is not an application or has no address an error.
	App(ctx context.Context, orgID, resourceID uuid.UUID) (App, error)
	// Access is nil when the user may open the application from ip, else
	// ErrNotFound.
	Access(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr) error
	// Claims are what the application learns about the user: email, name,
	// groups and the role claim of its preset.
	Claims(ctx context.Context, orgID, userID, resourceID uuid.UUID) (map[string]any, error)
}

// AppClient is an application client without its secret; RotatedAt is nil
// until the secret is rotated.
type AppClient struct {
	ID, OrgID, ResourceID uuid.UUID
	ClientID              string
	RedirectURIs          []string
	PKCE                  bool
	CreatedAt             time.Time
	RotatedAt             *time.Time
}

var (
	errAppsOff          = fmt.Errorf("oidc clients of applications are not served: %w", apperr.ErrFailedPrecondition)
	errNoAppClient      = fmt.Errorf("oidc client not found: %w", apperr.ErrNotFound)
	errRedirectCount    = fmt.Errorf("at most %d redirect_uris: %w", MaxRedirectURIs, apperr.ErrInvalidArgument)
	errRedirectLen      = fmt.Errorf("redirect_uri must be at most %d bytes: %w", maxRedirectURILen, apperr.ErrInvalidArgument)
	errRedirectForm     = fmt.Errorf("redirect_uri must be a plain URL without a query or fragment: %w", apperr.ErrInvalidArgument)
	errRedirectReserved = fmt.Errorf("redirect_uri must not be under /.werbot: %w", apperr.ErrInvalidArgument)
	errRedirectTwice    = fmt.Errorf("redirect_uri is listed twice: %w", apperr.ErrInvalidArgument)
)

// managesAppClients lets an owner or admin, never an agent, manage
// application clients while they are served.
func (p *Provider) managesAppClients(pr principal.Principal) error {
	if err := person(pr); err != nil {
		return err
	}
	if !pr.Manager() {
		return apperr.ErrPermissionDenied
	}
	if p.apps == nil {
		return errAppsOff
	}
	return nil
}

// GetAppClient is the client of the application resourceID.
func (p *Provider) GetAppClient(ctx context.Context, pr principal.Principal, resourceID uuid.UUID) (AppClient, error) {
	if err := p.managesAppClients(pr); err != nil {
		return AppClient{}, err
	}
	var row dbq.OidcAppClient
	err := dbx.InOrg(ctx, p.pool, pr.OrgID, pr.UserID, func(tx pgx.Tx) (err error) {
		row, err = dbq.New(tx).GetAppClient(ctx, dbq.GetAppClientParams{ResourceID: resourceID, OrgID: pr.OrgID})
		return orNoAppClient(err)
	})
	return appClientOf(row), err
}

// SetAppClient creates the client of the application resourceID and returns
// its secret, shown only here, or changes the redirect URIs and the PKCE rule
// of the one it has (secret ""). No redirectURIs is the application's default
// address, also on update; pkce nil is its default rule on create and no
// change on update. Audit idp.client.create or idp.client.update, without the
// secret.
func (p *Provider) SetAppClient(ctx context.Context, pr principal.Principal, resourceID uuid.UUID, redirectURIs []string, pkce *bool) (AppClient, string, error) {
	if err := p.managesAppClients(pr); err != nil {
		return AppClient{}, "", err
	}
	app, err := p.apps.App(ctx, pr.OrgID, resourceID) // before the transaction: it takes connections of its own
	if err != nil {
		return AppClient{}, "", err
	}
	if len(redirectURIs) == 0 {
		redirectURIs = []string{app.Origin + app.RedirectPath}
	}
	if err := checkRedirectURIs(app.Origin, redirectURIs); err != nil {
		return AppClient{}, "", err
	}
	if pkce != nil {
		app.PKCE = *pkce
	}
	secret, sealed, keyID, err := p.newAppSecret(ctx, pr.OrgID)
	if err != nil {
		return AppClient{}, "", err
	}
	arg := dbq.InsertAppClientParams{ClientID: newAppClientID(), SecretCiphertext: sealed, KeyID: keyID,
		RedirectUris: redirectURIs, Pkce: app.PKCE, ResourceID: resourceID, OrgID: pr.OrgID}
	var row dbq.OidcAppClient
	var created bool
	err = dbx.InOrg(ctx, p.pool, pr.OrgID, pr.UserID, func(tx pgx.Tx) (err error) {
		row, created, err = putAppClient(ctx, tx, pr, arg, pkce)
		return err
	})
	switch {
	case err != nil:
		return AppClient{}, "", err
	case !created: // the client keeps its own secret
		secret = ""
	}
	return appClientOf(row), secret, nil
}

// putAppClient inserts arg, or updates the client the resource has already
// (also from a concurrent call) with its redirect URIs and pkce, and audits
// which.
func putAppClient(ctx context.Context, tx pgx.Tx, pr principal.Principal, arg dbq.InsertAppClientParams, pkce *bool) (row dbq.OidcAppClient, created bool, err error) {
	q := dbq.New(tx)
	row, err = q.InsertAppClient(ctx, arg)
	if err == nil {
		return row, true, auditAppClient(ctx, tx, pr, "create", row.ClientID, arg.ResourceID, map[string]any{"pkce": row.Pkce, "redirect_uris": row.RedirectUris})
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return row, false, err
	}
	row, err = q.UpdateAppClient(ctx, dbq.UpdateAppClientParams{RedirectUris: arg.RedirectUris, Pkce: pkce, ResourceID: arg.ResourceID, OrgID: arg.OrgID})
	if err != nil {
		return row, false, orNoAppClient(err)
	}
	return row, false, auditAppClient(ctx, tx, pr, "update", row.ClientID, arg.ResourceID, map[string]any{"pkce": row.Pkce, "redirect_uris": row.RedirectUris})
}

// RotateAppSecret replaces the secret of the client of resourceID and
// returns the new one, shown only here; the old one ends at once. Audit
// idp.client.rotate_secret.
func (p *Provider) RotateAppSecret(ctx context.Context, pr principal.Principal, resourceID uuid.UUID) (string, error) {
	if err := p.managesAppClients(pr); err != nil {
		return "", err
	}
	secret, sealed, keyID, err := p.newAppSecret(ctx, pr.OrgID)
	if err != nil {
		return "", err
	}
	err = p.changeAppClient(ctx, pr, "rotate_secret", resourceID, func(q *dbq.Queries) (string, error) {
		return q.RotateAppClientSecret(ctx, dbq.RotateAppClientSecretParams{SecretCiphertext: sealed, KeyID: keyID, ResourceID: resourceID, OrgID: pr.OrgID})
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}

// DeleteAppClient ends the client of resourceID. Audit idp.client.delete.
func (p *Provider) DeleteAppClient(ctx context.Context, pr principal.Principal, resourceID uuid.UUID) error {
	if err := p.managesAppClients(pr); err != nil {
		return err
	}
	return p.changeAppClient(ctx, pr, "delete", resourceID, func(q *dbq.Queries) (string, error) {
		return q.DeleteAppClient(ctx, dbq.DeleteAppClientParams{ResourceID: resourceID, OrgID: pr.OrgID})
	})
}

// changeAppClient runs change, which returns the client_id it changed, and
// audits it as verb; no row is ErrNotFound.
func (p *Provider) changeAppClient(ctx context.Context, pr principal.Principal, verb string, resourceID uuid.UUID, change func(*dbq.Queries) (string, error)) error {
	return dbx.InOrg(ctx, p.pool, pr.OrgID, pr.UserID, func(tx pgx.Tx) error {
		clientID, err := change(dbq.New(tx))
		if err != nil {
			return orNoAppClient(err)
		}
		return auditAppClient(ctx, tx, pr, verb, clientID, resourceID, nil)
	})
}

// auditAppClient writes idp.client.<verb>: the client, its resource and extra.
func auditAppClient(ctx context.Context, tx pgx.Tx, pr principal.Principal, verb, clientID string, resourceID uuid.UUID, extra map[string]any) error {
	data := map[string]any{"client_id": clientID, "resource_id": resourceID.String()}
	maps.Copy(data, extra)
	return auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &pr.OrgID, ActorUserID: &pr.UserID, ActorKind: "user", Action: "idp.client." + verb,
		TargetType: "resource", TargetID: resourceID.String(), IP: clientip.From(ctx), Data: data,
	})
}

// orNoAppClient is err, with errNoAppClient for no row.
func orNoAppClient(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errNoAppClient
	}
	return err
}

// checkRedirectURIs: at most MaxRedirectURIs different plain URLs on origin,
// none on a path the gateway keeps for itself.
// The slash after the origin keeps a longer host, a port and a userinfo out.
func checkRedirectURIs(origin string, uris []string) error {
	if len(uris) > MaxRedirectURIs {
		return errRedirectCount
	}
	for i, uri := range uris {
		u, err := url.Parse(uri)
		switch {
		case !strings.HasPrefix(uri, origin+"/"):
			return fmt.Errorf("redirect_uri must start with %s/: %w", origin, apperr.ErrInvalidArgument)
		case len(uri) > maxRedirectURILen:
			return errRedirectLen
		case err != nil || strings.ContainsAny(uri, "?#") || u.String() != uri:
			return errRedirectForm
		case gatewayPath(u.Path):
			return errRedirectReserved
		case slices.Contains(uris[:i], uri):
			return errRedirectTwice
		}
	}
	return nil
}

// gatewayPath reports whether the gateway answers p itself instead of the
// application: /.werbot and below, once cleaned, as namespace of
// internal/gateway/httpsfront decides it.
func gatewayPath(p string) bool {
	p = path.Clean("/" + p)
	return p == "/.werbot" || strings.HasPrefix(p, "/.werbot/")
}

// newAppClientID is AppClientPrefix and 16 random bytes in lower-case base32
// without padding (26 chars).
func newAppClientID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return AppClientPrefix + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

// newAppSecret is a client secret (AppSecretPrefix and 32 random bytes in
// base64url) and its sealed form.
func (p *Provider) newAppSecret(ctx context.Context, orgID uuid.UUID) (secret string, sealed []byte, keyID string, err error) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	secret = AppSecretPrefix + base64.RawURLEncoding.EncodeToString(b)
	sealed, keyID, err = p.appKeys.Seal(ctx, orgID, []byte(secret))
	return secret, sealed, keyID, err
}

// appClientOf is the AppClient of a row.
func appClientOf(r dbq.OidcAppClient) AppClient {
	return AppClient{ID: r.ID, OrgID: r.OrgID, ResourceID: r.ResourceID, ClientID: r.ClientID, RedirectURIs: r.RedirectUris,
		PKCE: r.Pkce, CreatedAt: r.CreatedAt, RotatedAt: r.RotatedAt}
}
