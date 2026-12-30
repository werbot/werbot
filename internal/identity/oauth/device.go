package oauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Device codes (RFC 8628). The device code is stored only as its SHA-256;
// the user code is what the person types on the device page.

var (
	errNoDevice      = fmt.Errorf("device code: %w", apperr.ErrNotFound)
	errUnknownDevice = errors.New("unknown device code")                           // op answers access_denied
	errSlowDown      = fmt.Errorf("polled too fast: %w", context.DeadlineExceeded) // op answers slow_down
)

// deviceGrant is the approved code a poll found: the token step of the same
// request consumes it.
type deviceGrant struct {
	id, orgID uuid.UUID
	userID    *uuid.UUID
}

// StoreDeviceAuthorization implements op.DeviceAuthorizationStorage; the
// scopes follow the loopback rule (offline_access required).
func (s *storage) StoreDeviceAuthorization(ctx context.Context, clientID, deviceCode, userCode string, expires time.Time, scopes []string) error {
	if err := checkScopes(scopes); err != nil {
		return err
	}
	ri := requestInfo(ctx)
	return dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		return dbq.New(tx).CreateDeviceCode(ctx, dbq.CreateDeviceCodeParams{
			DeviceCodeHash: hashSecret(deviceCode), UserCode: userCode, ClientID: clientID, Scopes: scopes,
			ClientHostname: ri.hostname, ClientIp: ri.ipPtr(), OrgHint: ri.orgHint, ExpiresAt: expires,
		})
	})
}

// GetDeviceAuthorizatonState implements op.DeviceAuthorizationStorage (op's
// spelling). A used or ended code reads as expired (expired_token); only an
// unknown code is an error (access_denied, R11); a pending code polled too fast,
// and one that the database does not tell, are errSlowDown (slow_down).
func (s *storage) GetDeviceAuthorizatonState(ctx context.Context, clientID, deviceCode string) (*op.DeviceAuthorizationState, error) {
	r, err := s.pollDevice(ctx, clientID, deviceCode)
	if err != nil {
		return nil, err
	}
	st := &op.DeviceAuthorizationState{ClientID: clientID, Scopes: r.Scopes}
	switch {
	case r.Status == "denied":
		st.Denied = true
	case !r.Live || r.Status == "used":
		// zero Expires: already past
	case r.Status == "approved" && r.OrgID != nil: // approve always sets org_id; without it, stay pending
		st.Done, st.Subject, st.Audience = true, r.UserID.String(), []string{Audience}
		requestInfo(ctx).device = &deviceGrant{id: r.ID, orgID: *r.OrgID, userID: r.UserID}
	default: // pending
		st.Expires = r.ExpiresAt
	}
	return st, nil
}

// pollDevice records a poll of deviceCode. A pending code polled again within
// DevicePollInterval (database clock) returns errSlowDown: op answers
// slow_down only for context.DeadlineExceeded (RFC 8628 §3.5).
func (s *storage) pollDevice(ctx context.Context, clientID, deviceCode string) (dbq.PollDeviceCodeRow, error) {
	var r dbq.PollDeviceCodeRow
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		var err error
		r, err = dbq.New(tx).PollDeviceCode(ctx, dbq.PollDeviceCodeParams{DeviceCodeHash: hashSecret(deviceCode), ClientID: clientID})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return r, errUnknownDevice
	case err != nil: // any answer but slow_down ends the polling (RFC 8628 §3.5)
		slog.WarnContext(ctx, "oauth: device code not read, the client goes on polling", "err", err)
		return r, fmt.Errorf("%w: %w", errSlowDown, err)
	case r.Status == "pending" && r.Live && r.PrevPollAt != nil && r.LastPollAt.Sub(*r.PrevPollAt) < DevicePollInterval:
		return r, errSlowDown
	}
	return r, nil
}

// exchangeDevice consumes the approved code the poll found and opens its
// cli_session: of concurrent polls exactly one wins, the others get invalid_grant. One that
// others hold up, or that has no database, answers slow_down, so the client goes on polling and
// the approval is not lost; op gives a poll 4 s, less than the tries of orgstate.SignIn take
// together.
func (s *storage) exchangeDevice(ctx context.Context) (string, string, time.Time, error) {
	d := requestInfo(ctx).device
	if d == nil {
		return "", "", time.Time{}, oidc.ErrInvalidGrant()
	}
	id, refresh, expires, err := s.openSession(ctx, "device", d.orgID, d.userID, func(ctx context.Context, q *dbq.Queries) (dbq.ConsumeAuthRequestRow, error) {
		r, err := q.ConsumeDeviceCode(ctx, d.id)
		return dbq.ConsumeAuthRequestRow(r), err
	})
	if databaseAway(err) {
		err = oidc.ErrSlowDown().WithParent(err)
	}
	return id, refresh, expires, err
}

// LookupDeviceCode returns the pending (live) code the person typed.
func (p *Provider) LookupDeviceCode(ctx context.Context, pr principal.Principal, userCode string) (ClientInfo, error) {
	code, err := consentUserCode(pr, userCode)
	if err != nil {
		return ClientInfo{}, err
	}
	r, err := p.pendingDevice(ctx, pr, code)
	if err != nil {
		return ClientInfo{}, err
	}
	return clientInfo(r), nil
}

// pendingDevice reads the pending device code for the caller.
func (p *Provider) pendingDevice(ctx context.Context, pr principal.Principal, code string) (dbq.GetPendingAuthRequestRow, error) {
	return p.pendingRow(ctx, errNoDevice, func(q *dbq.Queries) (dbq.GetPendingAuthRequestRow, error) {
		r, err := q.GetPendingDeviceCode(ctx, dbq.GetPendingDeviceCodeParams{UserCode: code, CallerOrgID: pr.OrgID})
		return dbq.GetPendingAuthRequestRow(r), err
	})
}

// ApproveDeviceCode binds the pending code to the caller; the next poll gets
// tokens. A code for another organization is refused and stays pending.
func (p *Provider) ApproveDeviceCode(ctx context.Context, pr principal.Principal, userCode string) error {
	code, err := consentUserCode(pr, userCode)
	if err != nil {
		return err
	}
	if _, err := p.users.Membership(ctx, pr.OrgID, pr.UserID); err != nil {
		return err
	}
	r, err := p.pendingDevice(ctx, pr, code)
	if err != nil {
		return err
	}
	if err := matchOrgHint(r.OrgHint, pr.OrgID, r.OrgName); err != nil {
		return err
	}
	if err := p.limitApproval(ctx, pr.UserID); err != nil {
		return err
	}
	return p.approve(ctx, pr, errNoDevice, func(ctx context.Context, tx pgx.Tx) (int64, error) {
		return dbq.New(tx).ApproveDeviceCode(ctx, dbq.ApproveDeviceCodeParams{UserCode: code, UserID: &pr.UserID, OrgID: &pr.OrgID,
			IdpBound: pr.IdPBound, SessionID: &pr.SessionID})
	})
}

// DenyDeviceCode refuses the pending code; the next poll gets access_denied.
func (p *Provider) DenyDeviceCode(ctx context.Context, pr principal.Principal, userCode string) error {
	code, err := consentUserCode(pr, userCode)
	if err != nil {
		return err
	}
	return p.update(ctx, errNoDevice, func(tx pgx.Tx) (int64, error) { return dbq.New(tx).DenyDeviceCode(ctx, code) })
}

// consentUserCode: a browser session and a well-formed user code.
func consentUserCode(pr principal.Principal, userCode string) (string, error) {
	if err := requireCookie(pr); err != nil {
		return "", err
	}
	return normalizeUserCode(userCode)
}

// normalizeUserCode accepts any case, spaces and dashes; the rest must be
// exactly the 8 letters of op.UserCodeBase20, returned as XXXX-XXXX.
func normalizeUserCode(s string) (string, error) {
	s = strings.ToUpper(strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s))
	if len(s) != 8 || strings.Trim(s, op.CharSetBase20) != "" {
		return "", fmt.Errorf("user code: %w", apperr.ErrInvalidArgument)
	}
	return s[:4] + "-" + s[4:], nil
}
