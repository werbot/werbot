package p3stand

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"connectrpc.com/connect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// The remote MCP client of the stand: its client metadata document is
// test/targets/cimd/client.json, served by the cimd container.
const (
	CIMDClientID = "https://cimd.werbot.test/client.json"
	CIMDRedirect = "http://127.0.0.1:9/cb" // the only redirect_uris entry; nothing listens there
)

// MCPToken runs the OAuth flow of a remote MCP client (PKCE S256, scope mcp offline_access)
// as the user whose session cookie hc carries, and returns the access
// token: /oauth/authorize, consent (ApproveAuthRequest), the callback, the
// code of the redirect to CIMDRedirect, /oauth/token. base is where the
// harness reaches the server; resource is <WERBOT_PUBLIC_URL>/mcp, the
// token's audience. Redirects the server builds on its public URL are
// followed on base.
func MCPToken(ctx context.Context, hc *http.Client, base, resource, clientID string) (string, error) {
	verifier, challenge := pkce()
	state := randomString()
	noFollow := &http.Client{Transport: hc.Transport, Jar: hc.Jar, Timeout: hc.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	consent, err := location(ctx, noFollow, base+"/oauth/authorize?"+url.Values{
		"client_id": {clientID}, "response_type": {"code"}, "scope": {"mcp offline_access"}, "redirect_uri": {CIMDRedirect}, "state": {state},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "resource": {resource}}.Encode())
	if err != nil {
		return "", fmt.Errorf("authorize: %w", err)
	}
	ok, err := werbotv1connect.NewOAuthConsentServiceClient(hc, base).ApproveAuthRequest(ctx,
		connect.NewRequest(&werbotv1.ApproveAuthRequestRequest{Id: consent.Query().Get("id")}))
	if err != nil {
		return "", fmt.Errorf("consent: %w", err)
	}
	callback, err := onBase(base, ok.Msg.GetRedirectUrl())
	if err != nil {
		return "", err
	}
	back, err := location(ctx, noFollow, callback)
	if err != nil {
		return "", fmt.Errorf("callback: %w", err)
	}
	code, err := codeFrom(back, state)
	if err != nil {
		return "", err
	}
	return exchange(ctx, hc, base, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {CIMDRedirect},
		"client_id": {clientID}, "code_verifier": {verifier}, "resource": {resource}})
}

// pkce is a fresh S256 pair: a 32-byte verifier and its challenge.
func pkce() (verifier, challenge string) {
	verifier = randomString()
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// randomString is 32 random bytes in base64url without padding.
func randomString() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// location GETs u without following a redirect and returns the redirect's target.
func location(ctx context.Context, c *http.Client, u string) (*url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode/100 != 3 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return nil, fmt.Errorf("status %d: %s", res.StatusCode, body)
	}
	return res.Location()
}

// codeFrom is the authorization code of the redirect u to the client, which
// must carry state.
func codeFrom(u *url.URL, state string) (string, error) {
	q := u.Query()
	switch {
	case q.Get("error") != "":
		return "", fmt.Errorf("authorization error %s: %s", q.Get("error"), q.Get("error_description"))
	case q.Get("state") != state:
		return "", errors.New("redirect carries another state")
	case q.Get("code") == "":
		return "", errors.New("redirect carries no code")
	}
	return q.Get("code"), nil
}

// onBase is raw (absolute on the server's public URL, or a path) on base.
func onBase(base, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	u.Scheme, u.Host = b.Scheme, b.Host
	return u.String(), nil
}

// exchange posts form to /oauth/token and returns the access token.
func exchange(ctx context.Context, hc *http.Client, base string, form url.Values) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&tok); err != nil {
		return "", fmt.Errorf("token: status %d: %w", res.StatusCode, err)
	}
	if res.StatusCode != http.StatusOK || tok.AccessToken == "" {
		return "", fmt.Errorf("token: status %d: %s", res.StatusCode, tok.Error)
	}
	return tok.AccessToken, nil
}
