package oauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/rate"
)

// cimdResolver resolves client_id URLs through oauth_client_metadata, a
// cache shared by every replica; a failed fetch is recorded there but never
// served from it.
type cimdResolver struct {
	pool    *pgxpool.Pool
	httpc   *http.Client
	allowed func(ctx context.Context, orgID uuid.UUID) ([]string, error)
}

// CIMDFetchPerIP is how many document fetches (cache misses) one client IP
// starts per minute.
const CIMDFetchPerIP = 30

// NewCIMDResolver returns the ClientResolver. httpc fetches documents
// (safehttp.NewClient(CIMDFetchTimeout) in the server); its redirects are
// never followed whatever its CheckRedirect. allowed lists an
// organization's client domains (nil: none, any client); its error refuses.
func NewCIMDResolver(pool *pgxpool.Pool, httpc *http.Client, allowed func(ctx context.Context, orgID uuid.UUID) ([]string, error)) ClientResolver {
	c := *httpc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cimdResolver{pool: pool, httpc: &c, allowed: allowed}
}

// Resolve implements ClientResolver.
func (r *cimdResolver) Resolve(ctx context.Context, clientID string) (*ClientMetadata, error) {
	if clientID == ClientCLI {
		return &ClientMetadata{ClientID: ClientCLI, Kind: ClientKindCLI, RedirectURIs: cliClient{}.RedirectURIs()}, nil
	}
	if _, err := ValidateClientIDURL(clientID); err != nil {
		return nil, fmt.Errorf("client %q: %w", clientID, apperr.ErrNotFound)
	}
	doc, err := r.cached(ctx, clientID)
	if err != nil || doc != nil {
		return doc, err
	}
	if err := r.limit(ctx); err != nil {
		return nil, err
	}
	body, ttl, err := r.fetch(ctx, clientID)
	if err == nil {
		doc, err = ParseCIMD(clientID, body)
	}
	if err != nil {
		r.save(ctx, clientID, nil, 0, err.Error())
		return nil, fmt.Errorf("%w: %w", err, apperr.ErrInvalidArgument)
	}
	r.save(ctx, clientID, body, ttl, "")
	return doc, nil
}

// cached returns the live cached document of clientID, nil without one.
func (r *cimdResolver) cached(ctx context.Context, clientID string) (*ClientMetadata, error) {
	var body []byte
	err := dbx.System(ctx, r.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		var err error
		body, err = dbq.New(tx).GetClientMetadata(ctx, clientID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseCIMD(clientID, body)
}

// limit counts a fetch of the request's client IP (clientip in ctx; none,
// as outside an HTTP request: no limit). Over CIMDFetchPerIP a minute is
// apperr.ErrResourceExhausted, a limiter error apperr.ErrUnavailable: no
// fetch either way.
func (r *cimdResolver) limit(ctx context.Context) error {
	ip := clientip.From(ctx)
	if !ip.IsValid() {
		return nil
	}
	ok, err := rate.Allow(ctx, r.pool, "cimd:ip:"+ip.String(), CIMDFetchPerIP, time.Minute)
	switch {
	case err != nil:
		return fmt.Errorf("client metadata fetch limit: %w: %w", err, apperr.ErrUnavailable)
	case !ok:
		return fmt.Errorf("client metadata fetches: %w", apperr.ErrResourceExhausted)
	}
	return nil
}

// fetch GETs the document: 200 only, at most CIMDMaxBytes, with its cache lifetime.
func (r *cimdResolver) fetch(ctx context.Context, clientID string) ([]byte, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := r.httpc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("client metadata: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("client metadata: status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, CIMDMaxBytes+1))
	if err != nil {
		return nil, 0, fmt.Errorf("client metadata: %w", err)
	}
	if len(body) > CIMDMaxBytes {
		return nil, 0, fmt.Errorf("client metadata: larger than %d bytes", CIMDMaxBytes)
	}
	return body, cacheTTL(res.Header), nil
}

// save records a fetch: a document for ttl, or (body nil) the error with
// the row already expired. A failed write is logged: the next request fetches again.
func (r *cimdResolver) save(ctx context.Context, clientID string, body []byte, ttl time.Duration, fetchErr string) {
	p := dbq.SaveClientMetadataParams{ClientID: clientID, Document: body, TtlSecs: ttl.Seconds()}
	if body == nil {
		p.Error = &fetchErr
	}
	err := dbx.System(ctx, r.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		return dbq.New(tx).SaveClientMetadata(ctx, p)
	})
	if err != nil {
		slog.WarnContext(ctx, "oauth: client metadata cache", "client_id", clientID, "err", err)
	}
}

// cacheTTL: Cache-Control max-age, else Expires - Date; no-store, no-cache
// or neither header: CIMDMinTTL; always within CIMDMinTTL and CIMDMaxTTL.
func cacheTTL(h http.Header) time.Duration {
	ttl, ok := maxAge(h.Get("Cache-Control"))
	if !ok {
		exp, err1 := http.ParseTime(h.Get("Expires"))
		date, err2 := http.ParseTime(h.Get("Date"))
		if err1 == nil && err2 == nil {
			ttl = exp.Sub(date)
		}
	}
	return min(max(ttl, CIMDMinTTL), CIMDMaxTTL)
}

// maxAge reads max-age from Cache-Control; no-store or no-cache is a zero
// lifetime, found.
func maxAge(cc string) (time.Duration, bool) {
	var ttl time.Duration
	found := false
	for d := range strings.SplitSeq(cc, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(d), "=")
		switch strings.ToLower(k) {
		case "no-store", "no-cache":
			return 0, true
		case "max-age":
			if n, err := strconv.ParseInt(strings.Trim(v, `"`), 10, 64); err == nil && n >= 0 {
				ttl, found = time.Duration(min(n, int64(CIMDMaxTTL/time.Second)))*time.Second, true
			}
		}
	}
	return ttl, found
}

// Allowed implements ClientResolver.
func (r *cimdResolver) Allowed(ctx context.Context, orgID uuid.UUID, clientID string) error {
	if clientID == ClientCLI {
		return nil
	}
	u, err := ValidateClientIDURL(clientID)
	if err != nil {
		return fmt.Errorf("client %q: %w", clientID, apperr.ErrNotFound)
	}
	var domains []string
	if r.allowed != nil {
		if domains, err = r.allowed(ctx, orgID); err != nil {
			return fmt.Errorf("client domains of %s: %w", orgID, err)
		}
	}
	if len(domains) == 0 {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	for _, d := range domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return nil
		}
	}
	return fmt.Errorf("client domain is not allowed: %w", apperr.ErrPermissionDenied)
}
