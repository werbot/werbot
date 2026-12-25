package session

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

const (
	ssoSP  = "https://sp.example.test/metadata"
	ssoACS = "https://sp.example.test/acs?idp=1"
)

// samlAnswer is what a client of the public SAML routes sees.
type samlAnswer struct {
	code                                          int
	body, location, contentType, caches, sniffing string
}

var (
	unknownSP      = samlAnswer{code: 404, body: "unknown service provider\n", contentType: "text/plain; charset=utf-8", sniffing: "nosniff"}
	invalidRequest = samlAnswer{code: 400, body: "invalid SAML request\n", contentType: "text/plain; charset=utf-8", sniffing: "nosniff"}
	noMetadata     = samlAnswer{code: 404, body: "404 page not found\n", contentType: "text/plain; charset=utf-8", sniffing: "nosniff"}
)

// samlCall sends an anonymous request to page of org; params go where the
// binding of method puts them.
func samlCall(t *testing.T, h http.Handler, method, org, page string, params url.Values) samlAnswer {
	t.Helper()
	target, body := "/saml/"+org+"/"+page, io.Reader(nil)
	if method == http.MethodPost {
		body = strings.NewReader(params.Encode())
	} else if params != nil {
		target += "?" + params.Encode()
	}
	req := httptest.NewRequestWithContext(t.Context(), method, target, body)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	head := rec.Header()
	return samlAnswer{rec.Code, rec.Body.String(), head.Get("Location"), head.Get("Content-Type"), head.Get("Cache-Control"),
		head.Get("X-Content-Type-Options")}
}

// sso sends the authentication request "_r1" of issuer in both bindings,
// which must answer the same, without the body of a redirect.
func sso(t *testing.T, h http.Handler, org, issuer, acs, relayState string) samlAnswer {
	t.Helper()
	doc := samltest.AuthnRequest("_r1", issuer, acs)
	get := samlCall(t, h, http.MethodGet, org, "sso", samltest.RedirectParams(doc, relayState))
	post := samlCall(t, h, http.MethodPost, org, "sso", samltest.PostParams(doc, relayState))
	if get.code == http.StatusSeeOther {
		get.body, get.contentType = "", "" // net/http writes a link into the answer of a GET
	}
	assert.Equal(t, get, post, "the bindings differ")
	return get
}

// toConsole is the redirect to the page of the console id in the UI.
func toConsole(id uuid.UUID, relayState string) samlAnswer {
	return samlAnswer{code: http.StatusSeeOther, caches: "no-store", location: "https://ui.example.test/apps/" + id.String() + "/console?" +
		url.Values{"in_response_to": {"_r1"}, "relay_state": {relayState}}.Encode()}
}

// ssoConsole inserts a resource of org with cfg stored as inventory stores it.
func (e appEnv) ssoConsole(t *testing.T, org uuid.UUID, name, typ string, cfg proto.Message) uuid.UUID {
	t.Helper()
	raw, err := protojson.Marshal(cfg)
	require.NoError(t, err)
	return e.scalarID(t, "INSERT INTO resource (org_id, name, type, category, config) VALUES ($1, $2, $3, 'clouds', $4) RETURNING id",
		org, name, typ, string(raw))
}

func (e appEnv) ssoGCP(t *testing.T, org uuid.UUID, name, issuer, acs string) uuid.UUID {
	t.Helper()
	return e.ssoConsole(t, org, name, "gcp_console", &gcpconsolev1.Config{SpEntityId: issuer, AcsUrl: acs})
}
