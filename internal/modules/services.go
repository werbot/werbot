package modules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// maxMailRecipients bounds the addresses of one Host.Mail.
const maxMailRecipients = 50

// identName is a leader name or a NOTIFY channel.
var identName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

func (m *module) Auth() sdk.Auth { return auth{} }

// SafeHTTP is a copy of the host's safehttp client: its transport is shared.
func (m *module) SafeHTTP() *http.Client {
	c := *m.host.http
	return &c
}

// Audit writes e as the module's audit event: actor kind user with
// ActorUserID, else system; the client IP of the request without HideIP.
func (m *module) Audit(ctx context.Context, tx pgx.Tx, e sdk.AuditEvent) error {
	data, err := auditData(e.Data)
	if err != nil {
		return err
	}
	ev := auditlog.Event{ActorUserID: e.ActorUserID, ActorKind: "system", Action: e.Action, TargetType: e.TargetType,
		TargetID: e.TargetID, Data: data}
	if !e.HideIP {
		ev.IP = clientip.From(ctx)
	}
	if e.ActorUserID != nil {
		ev.ActorKind = "user"
	}
	if e.OrgID != uuid.Nil {
		ev.OrgID = &e.OrgID
	}
	return auditlog.Write(ctx, tx, ev)
}

// auditData turns v into a JSON object; nil stays nil. The mark of support access
// is dropped, since only auditlog sets it: a module that passes on data with this
// key still gets its event.
func auditData(v any) (map[string]any, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("sdk: audit data: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("sdk: audit data must be a JSON object: %w", err)
	}
	delete(out, auditlog.SupportKey)
	return out, nil
}

func (m *module) Seal(plaintext []byte) ([]byte, string, error) {
	return m.host.cfg.Box.Seal(plaintext)
}

func (m *module) Open(ciphertext []byte, keyID string) ([]byte, error) {
	return m.host.cfg.Box.Open(ciphertext, keyID)
}

var (
	errOrgMismatch = errors.New("sdk: organization mismatch")
	errNoOrgKeys   = errors.New("sdk: organization keys not served")
)

// orgKeys are the keys for a call about orgID: it names an organization, and
// not another one than the caller's or the job's of ctx. Every refusal is an
// error: the installation key never stands in.
func (m *module) orgKeys(ctx context.Context, orgID uuid.UUID) (*orgkey.Keys, error) {
	if orgID == uuid.Nil {
		return nil, dbx.ErrNoOrg
	}
	p, signedIn := principal.From(ctx)
	job, inJob := tenancy.OrgFrom(ctx)
	if signedIn && p.OrgID != orgID || inJob && job != orgID {
		return nil, errOrgMismatch
	}
	if m.host.cfg.Keys == nil {
		return nil, errNoOrgKeys
	}
	return m.host.cfg.Keys, nil
}

func (m *module) SealOrg(ctx context.Context, orgID uuid.UUID, plaintext []byte) ([]byte, string, error) {
	keys, err := m.orgKeys(ctx, orgID)
	if err != nil {
		return nil, "", err
	}
	return keys.Seal(ctx, orgID, plaintext)
}

func (m *module) OpenOrg(ctx context.Context, orgID uuid.UUID, ciphertext []byte, keyID string) ([]byte, error) {
	keys, err := m.orgKeys(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return keys.Open(ctx, orgID, ciphertext, keyID)
}

// Mail queues the module template ml.Template for each recipient in tx.
func (m *module) Mail(ctx context.Context, tx pgx.Tx, ml sdk.Mail) error {
	if _, ok := m.m.MailTemplates[ml.Template]; !ok {
		return fmt.Errorf("sdk: unknown mail template %q", ml.Template)
	}
	to, err := recipients(ctx, tx, ml)
	if err != nil {
		return err
	}
	for _, addr := range to {
		if err := m.host.cfg.Emails.EnqueueTx(ctx, tx, addr, m.m.Name+"."+ml.Template, ml.Data); err != nil {
			return err
		}
	}
	return nil
}

// recipients is ml.To and the emails of the enabled members of ml.OrgID with
// one of ml.ToRoles, support aside, each once, at most maxMailRecipients.
func recipients(ctx context.Context, tx pgx.Tx, ml sdk.Mail) ([]string, error) {
	to := slices.Clone(ml.To)
	if len(ml.ToRoles) > 0 {
		rows, err := tx.Query(ctx, `SELECT u.email FROM membership m JOIN users u ON u.id = m.user_id
			WHERE m.org_id = $1 AND m.role = ANY($2) AND m.disabled_at IS NULL AND m.support_request_id IS NULL ORDER BY u.email`, ml.OrgID, ml.ToRoles)
		if err != nil {
			return nil, fmt.Errorf("sdk: mail recipients: %w", err)
		}
		emails, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("sdk: mail recipients: %w", err)
		}
		to = append(to, emails...)
	}
	slices.Sort(to)
	to = slices.Compact(to)
	if len(to) > maxMailRecipients {
		return nil, fmt.Errorf("sdk: mail to %d addresses, at most %d", len(to), maxMailRecipients)
	}
	return to, nil
}

// Notify sends payload on channel in tx.
func (m *module) Notify(ctx context.Context, tx pgx.Tx, channel, payload string) error {
	if !identName.MatchString(channel) {
		return fmt.Errorf("sdk: invalid channel %q", channel)
	}
	_, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", channel, payload)
	return err
}

// Allow counts key in the module's rate namespace; wait runs to the end of
// the fixed window (aligned on the Unix epoch, like rate.Allow).
func (m *module) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error) {
	if window <= 0 {
		return false, 0, errors.New("sdk: Allow window must be positive")
	}
	ok, err := rate.Allow(ctx, m.host.cfg.Pool, "ee:"+m.m.Name+":"+key, limit, window)
	if err != nil || ok {
		return ok, 0, err
	}
	return false, window - time.Duration(time.Now().UnixNano())%window, nil
}

func (m *module) Metrics() sdk.Metrics { return registry{r: m.host.cfg.Metrics} }

// auth implements sdk.Auth with the rules of the core.
type auth struct{ sdk.Implemented }

func (auth) Principal(ctx context.Context) (sdk.Principal, error) {
	p, err := principal.Require(ctx)
	return toSDK(p), apperr.ToConnect(err)
}

func (auth) RequireRole(ctx context.Context, roles ...string) (sdk.Principal, error) {
	p, err := principal.RequireRole(ctx, roles...)
	return toSDK(p), apperr.ToConnect(err)
}

func (auth) RequireFreshMFA(ctx context.Context) error { return identity.CheckFreshMFA(ctx) }

func (auth) RequireInstanceAdmin(ctx context.Context) error {
	return apperr.ToConnect(principal.RequireInstanceAdmin(ctx))
}

// StillInstanceAdmin reads the right under the lock of the installation, which the
// removal of an instance admin takes too.
func (a auth) StillInstanceAdmin(ctx context.Context, tx pgx.Tx) error {
	if err := a.RequireInstanceAdmin(ctx); err != nil {
		return err
	}
	if err := orgstate.LockInstallation(ctx, tx); err != nil {
		return apperr.Busy(err)
	}
	p, _ := principal.From(ctx)
	return apperr.Busy(orgstate.RequireAdmin(ctx, tx, p.UserID))
}

func (auth) ClientIP(ctx context.Context) netip.Addr { return clientip.From(ctx) }

func toSDK(p principal.Principal) sdk.Principal {
	return sdk.Principal{UserID: p.UserID, OrgID: p.OrgID, Role: p.Role, AgentID: p.AgentID, MFAAt: p.MFAAt}
}

// registry adapts *metrics.Registry to sdk.Metrics.
type registry struct {
	sdk.Implemented
	r *metrics.Registry
}

func (r registry) Counter(name, help string, labels ...string) sdk.Counter {
	return counter{Counter: r.r.Counter(name, help, labels...)}
}

func (r registry) Gauge(name, help string, labels ...string) sdk.Gauge {
	return gauge{Gauge: r.r.Gauge(name, help, labels...)}
}

func (r registry) Histogram(name, help string, buckets []float64, labels ...string) sdk.Histogram {
	return histogram{Histogram: r.r.Histogram(name, help, buckets, labels...)}
}

// counter, gauge and histogram are the core metrics as sealed sdk metrics;
// metrics stays free of the sdk (the client binary links it).
type (
	counter struct {
		sdk.Implemented
		*metrics.Counter
	}
	gauge struct {
		sdk.Implemented
		*metrics.Gauge
	}
	histogram struct {
		sdk.Implemented
		*metrics.Histogram
	}
)
