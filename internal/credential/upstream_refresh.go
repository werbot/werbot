package credential

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// refreshTxTimeout bounds the refresh transaction: the lock wait and the
// token request (upstreamHTTPTimeout).
const refreshTxTimeout = upstreamHTTPTimeout + 5*time.Second

// errReplan means the row got another issuer or client between the read
// and the lock (a reconnect): the refresh is planned again.
var errReplan = errors.New("mcp upstream token changed during refresh")

// issued is the token AccessToken returns, or the row it deleted.
type issued struct {
	token   string
	exp     time.Time
	revoked bool
}

// refreshPlan is what a refresh needs from outside the row lock: the
// resource, the token endpoint of the stored issuer and the client.
type refreshPlan struct {
	res    MCPUpstream
	issuer string
	tc     tokenClient
}

// AccessToken returns the member's access token for the resource. A token
// valid for more than 60 seconds (the refresh skew, `fresh` in queries.sql)
// is read without a lock. Otherwise, or when force asks (unless another
// call refreshed it in the last 30s), the resource, the stored issuer's
// metadata and the client secret are read first; only the token request
// runs under the row lock, which serialises refreshes across replicas and
// holds no other pool connection. A refresh goes only to the stored issuer;
// a refused grant deletes the row; a failed refresh keeps a still-valid
// token unless forced. No row or no refresh token is ErrUpstreamNotConnected.
func (u *Upstream) AccessToken(ctx context.Context, orgID, userID, resourceID uuid.UUID, force bool) (string, time.Time, error) {
	key := dbq.GetUpstreamTokenParams{OrgID: orgID, UserID: userID, ResourceID: resourceID}
	var row dbq.GetUpstreamTokenRow
	p, _ := principal.From(ctx)
	err := dbx.ReadInOrg(u.s.pool, orgID, p.UserID, func(r *dbx.Read) (err error) {
		row, err = newStore(r).GetUpstreamToken(ctx, key)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, ErrUpstreamNotConnected
	}
	if err != nil {
		return "", time.Time{}, err
	}
	out, err := u.ensure(ctx, key, row, force)
	if err == nil && out.revoked {
		err = ErrUpstreamNotConnected
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return out.token, out.exp, nil
}

// ensure returns row's token or refreshes it; a reconnect between the read
// and the lock plans the refresh once more.
func (u *Upstream) ensure(ctx context.Context, key dbq.GetUpstreamTokenParams, row dbq.GetUpstreamTokenRow, force bool) (issued, error) {
	for range 2 {
		if row.Fresh && (!force || row.Recent) {
			return u.current(row)
		}
		pl, err := u.plan(ctx, key, row)
		if err != nil {
			return u.fallback(ctx, row, force, err)
		}
		var out issued
		// Detached: once the server answered, the old refresh token is spent;
		// a caller that goes away must not lose the new one before COMMIT.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTxTimeout)
		err = u.s.tx(rctx, key.OrgID, func(st *dbq.Queries, tx pgx.Tx) (err error) {
			out, row, err = u.locked(rctx, st, tx, key, pl, force)
			return err
		})
		cancel()
		if !errors.Is(err, errReplan) {
			return out, err
		}
	}
	return issued{}, fmt.Errorf("%w: %w", apperr.ErrUnavailable, errReplan)
}

// plan reads, outside any transaction, what refreshing row needs.
func (u *Upstream) plan(ctx context.Context, key dbq.GetUpstreamTokenParams, row dbq.GetUpstreamTokenRow) (refreshPlan, error) {
	if row.RefreshCiphertext == nil {
		return refreshPlan{}, ErrUpstreamNotConnected
	}
	res, err := u.res.MCPUpstream(ctx, key.OrgID, key.ResourceID)
	if err != nil {
		return refreshPlan{}, err
	}
	asm, err := u.authServer(ctx, row.Issuer)
	if err != nil {
		return refreshPlan{}, err
	}
	sec, err := u.secret(ctx, key.OrgID, res, row.ClientID)
	if err != nil {
		return refreshPlan{}, err
	}
	return refreshPlan{res: res, issuer: row.Issuer, tc: tokenClient{asm.TokenEndpoint, row.ClientID, secretMethod(asm), sec}}, nil
}

// locked re-reads the row under its lock and refreshes it with pl unless
// another call already did; it uses tx only.
func (u *Upstream) locked(ctx context.Context, st *dbq.Queries, tx pgx.Tx, key dbq.GetUpstreamTokenParams, pl refreshPlan, force bool) (issued, dbq.GetUpstreamTokenRow, error) {
	lr, err := st.LockUpstreamToken(ctx, dbq.LockUpstreamTokenParams(key))
	if errors.Is(err, pgx.ErrNoRows) {
		return issued{}, dbq.GetUpstreamTokenRow{}, ErrUpstreamNotConnected
	}
	if err != nil {
		return issued{}, dbq.GetUpstreamTokenRow{}, err
	}
	r := dbq.GetUpstreamTokenRow(lr)
	switch {
	case r.Fresh && (!force || r.Recent):
		out, err := u.current(r)
		return out, r, err
	case r.Issuer != pl.issuer || r.ClientID != pl.tc.id:
		return issued{}, r, errReplan
	}
	out, err := u.refreshRow(ctx, st, tx, key, pl, r, force)
	return out, r, err
}

// refreshRow posts the row's refresh token under its lock and stores the
// answer; a refused grant deletes the row with its audit event.
func (u *Upstream) refreshRow(ctx context.Context, st *dbq.Queries, tx pgx.Tx, key dbq.GetUpstreamTokenParams, pl refreshPlan, r dbq.GetUpstreamTokenRow, force bool) (issued, error) {
	if r.RefreshCiphertext == nil {
		return issued{}, ErrUpstreamNotConnected
	}
	rt, err := u.s.box.Open(r.RefreshCiphertext, r.KeyID)
	if err != nil {
		return issued{}, fmt.Errorf("credential: open: %w", err)
	}
	t, err := u.token(ctx, pl.tc, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {string(rt)}, "resource": {pl.res.URL}})
	if errors.Is(err, errInvalidGrant) {
		if _, err := st.DeleteUpstreamToken(ctx, dbq.DeleteUpstreamTokenParams(key)); err != nil {
			return issued{}, err
		}
		return issued{revoked: true}, upstreamAudit(ctx, tx, key.OrgID, nil, key.ResourceID, "mcp_upstream.disconnect",
			map[string]any{"reason": "invalid_grant"})
	}
	if err != nil {
		return u.fallback(ctx, r, force, err)
	}
	row := stored{org: key.OrgID, user: key.UserID, resource: key.ResourceID, clientID: r.ClientID, issuer: r.Issuer,
		access: t.AccessToken, refresh: cmp.Or(t.RefreshToken, string(rt)), expiresIn: t.ExpiresIn, scopes: r.Scopes}
	if t.Scope != "" {
		row.scopes = strings.Fields(t.Scope)
	}
	exp, err := u.save(ctx, st, row)
	return issued{token: t.AccessToken, exp: exp}, err
}

// current opens the stored access token of r.
func (u *Upstream) current(r dbq.GetUpstreamTokenRow) (issued, error) {
	plain, err := u.s.box.Open(r.AccessCiphertext, r.KeyID)
	if err != nil {
		return issued{}, fmt.Errorf("credential: open: %w", err)
	}
	return issued{token: string(plain), exp: r.ExpiresAt}, nil
}

// fallback keeps a still-valid token when a refresh that was not forced
// fails; ErrUpstreamNotConnected and forced refreshes stay errors.
func (u *Upstream) fallback(ctx context.Context, r dbq.GetUpstreamTokenRow, force bool, err error) (issued, error) {
	if force || !r.Valid || errors.Is(err, ErrUpstreamNotConnected) {
		return issued{}, err
	}
	slog.WarnContext(ctx, "mcp upstream: refresh failed, the current token is kept", "err", err)
	return u.current(r)
}
