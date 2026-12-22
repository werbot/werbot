package credential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// Bounds of expires_in: none or below one second is an hour, more than a year is a year.
const (
	defaultExpiresIn = 3600
	maxExpiresIn     = 366 * 24 * 3600
)

// errInvalidGrant is the token endpoint refusing the grant (RFC 6749 §5.2).
var errInvalidGrant = errors.New("upstream refused the grant")

// tokenResponse is a token endpoint answer (RFC 6749 §5.1, §5.2).
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
}

// tokenClient is how Werbot authenticates at a token endpoint.
type tokenClient struct {
	endpoint, id, method, secret string
}

// token posts form to the token endpoint. Errors never carry the response
// body; invalid_grant is errInvalidGrant.
func (u *Upstream) token(ctx context.Context, tc tokenClient, form url.Values) (tokenResponse, error) {
	form.Set("client_id", tc.id)
	if tc.method == authPost && tc.secret != "" {
		form.Set("client_secret", tc.secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tc.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, precondition("upstream token endpoint is not a URL")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if tc.method == authBasic && tc.secret != "" {
		req.SetBasicAuth(url.QueryEscape(tc.id), url.QueryEscape(tc.secret))
	}
	c, _ := u.client()
	res, err := c.Do(req)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("%w: upstream token request failed", apperr.ErrUnavailable)
	}
	defer func() { _ = res.Body.Close() }()
	return readToken(res)
}

// readToken checks a token endpoint answer: a bearer token, expires_in
// bounded to (0, maxExpiresIn] with defaultExpiresIn for none.
func readToken(res *http.Response) (tokenResponse, error) {
	var t tokenResponse
	decodeErr := json.NewDecoder(res.Body).Decode(&t)
	switch {
	case res.StatusCode == http.StatusBadRequest && t.Error == "invalid_grant":
		return tokenResponse{}, errInvalidGrant
	case res.StatusCode != http.StatusOK:
		return tokenResponse{}, fmt.Errorf("%w: upstream token request failed: %d", apperr.ErrFailedPrecondition, res.StatusCode)
	case decodeErr != nil || t.AccessToken == "":
		return tokenResponse{}, precondition("upstream token response is not valid")
	case !strings.EqualFold(t.TokenType, "Bearer"):
		return tokenResponse{}, precondition("upstream token is not a bearer token")
	}
	if t.ExpiresIn <= 0 {
		t.ExpiresIn = defaultExpiresIn
	}
	t.ExpiresIn = min(t.ExpiresIn, maxExpiresIn)
	return t, nil
}

// secret returns the oauth_client_secret of res when clientID is its
// oauth_client_id; none stored is "".
func (u *Upstream) secret(ctx context.Context, orgID uuid.UUID, res MCPUpstream, clientID string) (string, error) {
	if res.ClientID == "" || res.ClientID != clientID {
		return "", nil
	}
	sec, err := u.s.Reveal(ctx, orgID, res.ID, SlotPrimary)
	if errors.Is(err, apperr.ErrNotFound) || (err == nil && sec.Kind != connector.CredentialOAuthClientSecret) {
		return "", nil
	}
	return string(sec.Value), err
}

// stored is a token row to write: refresh "" keeps none.
type stored struct {
	org, user, resource uuid.UUID
	clientID, issuer    string
	access, refresh     string
	expiresIn           int64
	scopes              []string
}

// save seals and upserts a token row inside tx; it returns the stored expiry.
// One key id stands for both tokens: they are sealed and written together.
func (u *Upstream) save(ctx context.Context, st *dbq.Queries, r stored) (time.Time, error) {
	access, keyID, err := u.s.seal(ctx, r.org, []byte(r.access))
	if err != nil {
		return time.Time{}, err
	}
	var refresh []byte
	if r.refresh != "" {
		if refresh, _, err = u.s.seal(ctx, r.org, []byte(r.refresh)); err != nil {
			return time.Time{}, err
		}
	}
	return st.UpsertUpstreamToken(ctx, dbq.UpsertUpstreamTokenParams{OrgID: r.org, UserID: r.user, ResourceID: r.resource,
		ClientID: r.clientID, Issuer: r.issuer, AccessCiphertext: access, RefreshCiphertext: refresh, KeyID: keyID,
		ExpiresIn: r.expiresIn, Scopes: append([]string{}, r.scopes...)})
}
