package clientauth

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	refreshBefore = time.Minute     // how close to expiry an access token is refreshed
	refreshTries  = 3               // of one refresh while the server is busy
	refreshPause  = 5 * time.Second // between them, without the profile lock
)

// Every refresh of this process holds refreshing for reading, so
// FinishRefreshes can wait for them; canceling refreshCtx ends them.
var (
	refreshing                  sync.RWMutex
	refreshCtx, cancelRefreshes = context.WithCancel(context.Background())
)

// FinishRefreshes waits for the running token refresh and cancels it after
// grace, so an ending process saves its new tokens when it can and leaves no
// profile lock behind. It returns at once when none is running. No refresh
// starts after it: call it once, right before the process exits.
func FinishRefreshes(grace time.Duration) {
	defer time.AfterFunc(grace, cancelRefreshes).Stop()
	refreshing.Lock()
}

// setTokens stores a token answer.
func (p *Profile) setTokens(tok tokenResponse) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		p.RefreshToken = tok.RefreshToken
	}
	p.AccessExpiry = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).UTC()
}

// liveToken is the access token; false when it needs a refresh.
func (p *Profile) liveToken() (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.AccessToken, time.Until(p.AccessExpiry) > refreshBefore
}

// TokenExpiry is when the access token expires. A refresh that outlived its
// caller may still change it, so AccessExpiry is not read directly after Token.
func (p *Profile) TokenExpiry() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.AccessExpiry
}

// Token returns a live access token, refreshing it when less than a minute is
// left. Callers share one refresh, and ctx ends the wait of its caller only: a
// refresh in progress goes on, because the server may have replaced the refresh
// token by then and ends the session when it sees the old one again. A caller
// whose ctx has already ended starts none.
func (p *Profile) Token(ctx context.Context) (string, error) {
	if tok, ok := p.liveToken(); ok {
		return tok, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	done := p.refreshes.DoChan("", func() (any, error) {
		refreshing.RLock()
		defer refreshing.RUnlock()
		return p.refreshPatiently(refreshCtx)
	})
	select {
	case res := <-done:
		tok, _ := res.Val.(string)
		return tok, res.Err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// refreshPatiently is refresh that tries again while the server is busy. The tokens stay as
// they are when it does not get through (ErrServerBusy).
func (p *Profile) refreshPatiently(ctx context.Context) (string, error) {
	for try := 1; ; try++ {
		tok, err := p.refresh(ctx)
		switch {
		case oauthCode(err) != codeBusy:
			return tok, err
		case try == refreshTries:
			return "", ErrServerBusy
		}
		if err := wait(ctx, refreshPause); err != nil {
			return "", err
		}
	}
}

// refresh gets a live access token under the profile lock; one runs at a time.
// A refresh made by another process in the meantime is reused, so concurrent
// commands rotate the refresh token once.
func (p *Profile) refresh(ctx context.Context) (string, error) {
	if tok, ok := p.liveToken(); ok { // the previous refresh ended just now
		return tok, nil
	}
	unlock, err := lockProfile(ctx, Dir(p.home, p.Server))
	if err != nil {
		return "", err
	}
	defer unlock()
	disk, err := load(p.home, p.Server)
	if err != nil {
		return "", err
	}
	if disk.OrgID != p.OrgID || disk.UserID != p.UserID {
		return "", ErrProfileChanged // taking its tokens would write them next to this process's organization
	}
	p.mu.Lock()
	p.AccessToken, p.RefreshToken, p.AccessExpiry = disk.AccessToken, disk.RefreshToken, disk.AccessExpiry
	p.mu.Unlock()
	if tok, ok := p.liveToken(); ok {
		return tok, nil
	}
	tok, err := tokenRequest(ctx, p.Server, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {disk.RefreshToken}})
	if oauthCode(err) == "invalid_grant" {
		return "", ErrLoginRequired // the profile stays; a later command tries again (Ruling R9)
	}
	if err != nil {
		return "", err
	}
	p.setTokens(tok)
	return tok.AccessToken, p.write()
}

// HTTPClient sends a fresh Bearer token with every request.
func (p *Profile) HTTPClient() *http.Client {
	return &http.Client{Transport: bearer{p}}
}

type bearer struct{ p *Profile }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := b.p.Token(r.Context())
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return http.DefaultTransport.RoundTrip(r)
}
