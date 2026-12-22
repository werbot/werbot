package session

import (
	"context"
	"crypto/x509"
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector/console"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/session/dbq"
)

// Handler serves the public addresses of the identity providers: the metadata
// and the sign-in that a service provider starts. Nobody is signed in here and
// nothing is written: the first key of an organization is not made either.
func (i *IdP) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /saml/{org_id}/metadata", i.serveMetadata)
	mux.HandleFunc("GET /saml/{org_id}/sso", i.serveSSO)
	mux.HandleFunc("POST /saml/{org_id}/sso", i.serveSSO)
	return mux
}

// pathOrg is the organization id of the path, false when it can name none: the
// zero id is no organization, and dbx refuses it with an error.
func pathOrg(r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("org_id"))
	return id, err == nil && id != uuid.Nil
}

// serveMetadata answers with the metadata of the organization of the path, 404
// when it is unknown or has no key yet.
func (i *IdP) serveMetadata(w http.ResponseWriter, r *http.Request) {
	orgID, ok := pathOrg(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	doc, err := i.metadata(r.Context(), orgID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		http.NotFound(w, r)
	case err != nil:
		samlFailed(w, r, orgID, err)
	default:
		w.Header().Set("Content-Type", "application/samlmetadata+xml")
		w.Header().Set("Cache-Control", "max-age=300")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(doc) //nolint:gosec // G705: stored certificates and addresses made of a parsed uuid, escaped as XML
	}
}

// metadata is the SAML metadata of orgID with the current certificate and,
// during a rotation, the next one; pgx.ErrNoRows without a key.
func (i *IdP) metadata(ctx context.Context, orgID uuid.UUID) ([]byte, error) {
	var row dbq.SamlIdpKey
	err := dbx.ReadInOrg(i.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = dbq.New(r).SAMLKey(ctx, orgID)
		return err
	})
	if err != nil {
		return nil, err
	}
	stored := []string{row.CertPem}
	if row.NextCertPem != nil {
		stored = append(stored, *row.NextCertPem)
	}
	certs := make([]*x509.Certificate, len(stored))
	for n, certPEM := range stored {
		if certs[n], err = certOf(certPEM); err != nil {
			return nil, err
		}
	}
	return samlidp.Metadata(i.address(orgID, "metadata"), i.address(orgID, "sso"), console.NameIDFormats, certs...)
}

// serveSSO sends the browser to the page of the UI that signs the user in to
// the console of the authentication request. The request names the console, but
// no address of it is a destination. An unknown organization, issuer or ACS URL
// has one answer.
func (i *IdP) serveSSO(w http.ResponseWriter, r *http.Request) {
	const unknown = "unknown service provider"
	orgID, ok := pathOrg(r)
	if !ok {
		http.Error(w, unknown, http.StatusNotFound)
		return
	}
	req, relayState, err := samlidp.ParseAuthnRequest(r)
	if err != nil {
		http.Error(w, "invalid SAML request", http.StatusBadRequest)
		return
	}
	id, err := i.requested(r.Context(), orgID, req)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		http.Error(w, unknown, http.StatusNotFound)
	case err != nil:
		samlFailed(w, r, orgID, err)
	default:
		page := i.cfg.WebURL + "/apps/" + id.String() + "/console?" +
			url.Values{"in_response_to": {req.ID}, "relay_state": {relayState}}.Encode()
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, page, http.StatusSeeOther) //nolint:gosec // G710: a page of the UI; the request gives only escaped query values
	}
}

// requested is the console of orgID that req comes from. The entity ID is not
// unique in an organization: an ACS URL in the request must match too, and when
// several consoles are left none is chosen (pgx.ErrNoRows).
func (i *IdP) requested(ctx context.Context, orgID uuid.UUID, req samlidp.AuthnRequest) (id uuid.UUID, err error) {
	err = dbx.ReadInOrg(i.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		id, err = dbq.New(r).SAMLConsole(ctx, dbq.SAMLConsoleParams{OrgID: orgID, Issuer: req.Issuer, AcsUrl: req.ACSURL})
		return err
	})
	return id, err
}

// samlFailed answers 500 without the cause and logs it, unless the client went
// away.
func samlFailed(w http.ResponseWriter, r *http.Request, orgID uuid.UUID, err error) {
	if r.Context().Err() == nil {
		slog.ErrorContext(r.Context(), "saml: request failed", "org_id", orgID, "err", err)
	}
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}
