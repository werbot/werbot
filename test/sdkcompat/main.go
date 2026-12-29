//go:build !windows

// Command sdkcompat is a stand-in for an EE build: its module compat uses
// every method of sdk.Host and sdk.GatewayHost, so a change of the sdk v1
// API that breaks modules breaks this build (go build ./test/sdkcompat).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/pkg/werbot"
	"github.com/werbot/werbot/pkg/werbot/server"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/audit"
	"github.com/werbot/werbot/sdk/secrets"
)

func init() {
	sdk.Register(sdk.Module{Name: "compat", Features: []sdk.Feature{sdk.FeatureSAML}, Workers: 1,
		MailTemplates: map[string]sdk.MailTemplate{"notice": {Subject: "Notice", HTML: `{{define "content"}}{{.text}}{{end}}`}},
		Init:          initServer, InitGateway: initGateway})
	secrets.Register(secretKind{})
}

func main() { werbot.Main("sdkcompat", server.Run) }

func initServer(ctx context.Context, h sdk.Host) error {
	_ = h.DB()
	_ = h.Entitled(string(sdk.FeatureSAML)) //nolint:staticcheck // the deprecated v1 method must keep compiling
	_ = h.License(sdk.FeatureSAML)
	h.Logger().Info("compat init")
	h.Metrics().Counter("compat_calls_total", "Calls.").Inc()
	h.Metrics().Gauge("compat_items", "Items.").Set(0)
	h.Metrics().Histogram("compat_seconds", "Latency.", []float64{1}).Observe(0)
	h.Subscribe("compat_changed", func(context.Context, string) {})
	h.OnLicenseChange(func(context.Context) {})
	h.Jobs().AddWorker("compat.job", func(context.Context, json.RawMessage) error { return nil })
	h.Jobs().Periodic("compat.job", time.Hour, struct{}{})
	h.Leader("main").Run(ctx, func(ctx context.Context) error { <-ctx.Done(); return nil })
	h.AddAuthConnector(connector{})
	h.AddApprovalRule(rule{})
	h.AddApprovalHook(hook{})
	h.AddApprovalChannel(channel{})
	h.AddAuditSink(sdk.AuditSinkKind{Kind: "compat", Feature: sdk.FeatureSAML, Formats: []string{"native"}, MaxEventAge: time.Hour,
		MaxBatch: 1, MaxBatchBytes: 1 << 10, Timeout: time.Second, Validate: validateSink, Deliver: deliverSink})
	_ = sdk.ValidRuleName("compat")
	_ = []string{sdk.VoteApprove, sdk.VoteDeny, sdk.ViaUI, sdk.ViaOnCall}
	_ = []string{sdk.ApprovalPending, sdk.ApprovalApproved, sdk.ApprovalDenied, sdk.ApprovalExpired}
	_ = []error{sdk.ErrNotEligible, sdk.ErrNotPending}
	ap := h.Approvals()
	_, _, _, _, _, _, _ = ap.Decide, ap.AddVote, ap.Get, ap.AddApprovers, ap.ResolveSubjects, ap.SetPolicyRule, ap.RevokeGrants
	a := sdk.Approval{}
	_, _, _, _, _, _ = a.Ticket, a.Title, a.Reason, a.URL, a.PolicyIDs, a.GrantsUntil
	id := h.Identity()
	_, _, _, _, _ = id.ExternalLogin, id.Deprovision, id.Reactivate, id.RevokeSessions, id.Provision
	_, _, _, _, _ = id.ApplyRoleMapping, id.CreateTeam, id.RenameTeam, id.DeleteTeam, id.SetTeamMember
	_ = id.UserByVerifiedEmail
	_ = sdk.ProvisionInput{Email: "a@example.com", Name: "A", LoginHint: "a"}
	_ = []string{sdk.ReasonSCIM, sdk.ReasonSSF, sdk.ReasonIdP}
	_ = []error{sdk.ErrAlreadyExists, sdk.ErrInvalidArgument, sdk.ErrLastOwner}
	_ = h.WebURL()
	_ = h.SafeHTTP()
	_ = h.IssueWorkloadJWT
	h.Handle("/api/ee/compat/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := serve(r.Context(), h); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	return nil
}

// serve uses the per-request services of h in one transaction.
func serve(ctx context.Context, h sdk.Host) error {
	p, err := h.Auth().RequireRole(ctx, "owner")
	if err != nil {
		return err
	}
	if _, err := h.Auth().Principal(ctx); err != nil {
		return err
	}
	if err := h.Auth().RequireFreshMFA(ctx); err != nil {
		return err
	}
	if _, _, err := h.Allow(ctx, p.UserID.String(), 10, time.Minute); err != nil {
		return err
	}
	sealed, keyID, err := h.Seal([]byte("x"))
	if err != nil {
		return err
	}
	if _, err := h.Open(sealed, keyID); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, h.DB(), func(tx pgx.Tx) error {
		if err := h.Audit(ctx, tx, sdk.AuditEvent{OrgID: p.OrgID, ActorUserID: &p.UserID, Action: "compat.call"}); err != nil {
			return err
		}
		if err := h.Mail(ctx, tx, sdk.Mail{OrgID: p.OrgID, ToRoles: []string{"owner"}, Template: "notice",
			Data: map[string]string{"text": "x"}}); err != nil {
			return err
		}
		if err := h.Notify(ctx, tx, "compat_changed", ""); err != nil {
			return err
		}
		return h.Jobs().Insert(ctx, tx, "compat.job", struct{}{}, sdk.InsertOpts{MaxAttempts: 1, Priority: 2})
	})
}

func initGateway(_ context.Context, h sdk.GatewayHost) error {
	_ = h.License(sdk.FeatureSAML)
	h.Logger().Info("compat gateway")
	h.Metrics().Counter("compat_gateway_total", "Gateway calls.").Add(1)
	return nil
}

// connector is an auth connector that supports nothing.
type connector struct{}

func (connector) Kind() string         { return "compat" }
func (connector) Feature() sdk.Feature { return sdk.FeatureSAML }

func (connector) List(context.Context, uuid.UUID) ([]sdk.IdPInfo, error) {
	return nil, sdk.ErrNotSupported
}

func (connector) Begin(context.Context, uuid.UUID, http.ResponseWriter, *http.Request) error {
	return sdk.ErrNotSupported
}

func (connector) Finish(context.Context, *http.Request) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	return sdk.IdPRef{}, sdk.ExternalIdentity{}, sdk.ErrNotSupported
}

func (connector) Password(context.Context, uuid.UUID, string, string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	return sdk.IdPRef{}, sdk.ExternalIdentity{}, sdk.ErrNotSupported
}

func (connector) Recheck(context.Context, uuid.UUID, string) (sdk.RecheckResult, error) {
	return sdk.RecheckResult{}, sdk.ErrNotSupported
}

func (connector) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	return nil, sdk.ErrNotSupported
}

// validateSink accepts a syslog config.
func validateSink(config json.RawMessage, _ []byte) error {
	var c audit.SyslogConfig
	if err := json.Unmarshal(config, &c); err != nil {
		return err
	}
	_ = []any{c.Address, c.CAPEM, c.TLS, c.MaxOctets, c.ClientCertPEM}
	if _, err := audit.HTTPClient("", time.Second); err != nil {
		return err
	}
	return c.Validate()
}

// deliverSink sends recs over syslog.
func deliverSink(ctx context.Context, cfg audit.SinkConfig, recs []audit.Record) error {
	for _, r := range recs {
		_ = []any{r.ID, r.OrgID, r.Category, r.Action, r.Class, r.Time, r.Body, r.Severity, r.Late, r.OriginalTime}
	}
	var c audit.SyslogConfig
	if err := json.Unmarshal(cfg.Config, &c); err != nil {
		return &audit.RetryAfterError{After: time.Minute}
	}
	_, _, _ = cfg.ID, cfg.Secret, cfg.Format
	return audit.SendSyslog(ctx, c, recs)
}

// rule is an approval rule that denies every approval.
type rule struct{}

func (rule) Name() string         { return "compat" }
func (rule) Feature() sdk.Feature { return sdk.FeatureSAML }

func (rule) Snapshot(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (rule) Evaluate(_ context.Context, a sdk.Approval, _ json.RawMessage, votes []sdk.Vote, _ time.Time) (sdk.Evaluation, error) {
	for _, v := range votes {
		_ = []any{v.UserID, v.Step, v.Decision, v.Via, v.Comment, v.At, v.GrantUntil}
	}
	_ = []any{a.ID, a.OrgID, a.AgentRunID, a.PolicyID, a.ResourceID, a.Kind, a.Status, a.CreatedAt, a.ExpiresAt}
	_ = sdk.Subjects{Users: []uuid.UUID{a.RequesterUserID}, Teams: nil}
	return sdk.Evaluation{Status: sdk.ApprovalDenied, Step: a.Step, StepDeadline: a.StepDeadline, Notify: []uuid.UUID{}}, nil
}

func (rule) Eligible(context.Context, sdk.Approval, json.RawMessage, uuid.UUID) (bool, error) {
	return false, nil
}

// hook is an approval hook that does nothing.
type hook struct{}

func (hook) OnCreate(context.Context, pgx.Tx, sdk.Approval) error { return nil }

// channel is an approval channel that delivers nothing.
type channel struct{}

func (channel) Kind() string         { return "compat" }
func (channel) Feature() sdk.Feature { return sdk.FeatureSAML }

func (channel) Notify(_ context.Context, n sdk.Notification) (string, error) {
	_ = []string{sdk.NotifyApproval, sdk.NotifyBreakGlass, sdk.NotifyAgentDangerous, sdk.NotifyDenial}
	_ = []any{n.OrgID, n.Kind, n.Approval, n.Recipients, n.Title, n.Text, n.URL, n.Status, n.ChatApprove}
	return "", nil
}

// secretKind is a secret store kind with every optional part; its Fetch uses
// the optional parts of the core's Auth.
type secretKind struct{}

var (
	_ secrets.Describer    = secretKind{}
	_ secrets.Retryable    = secretKind{}
	_ secrets.BatchFetcher = secretKind{}
)

func (secretKind) Kind() string         { return "compat_sm" }
func (secretKind) Scheme() string       { return "compat" }
func (secretKind) Feature() sdk.Feature { return sdk.FeatureCloudSecrets }

func (secretKind) AuthMethods() map[string]secrets.Material {
	return map[string]secrets.Material{"jwt": secrets.MaterialJWT, "key": secrets.MaterialSecret,
		"pod": secrets.MaterialSAToken, "cert": secrets.MaterialCert}
}

func (secretKind) ValidateStore(s secrets.Store) (secrets.Store, error) {
	_ = []any{s.ID, s.Name, s.Kind, s.Address, s.Namespace, s.CAPEM, s.KVMounts, s.AuthMethod, s.AuthConfig}
	return s, nil
}

func (secretKind) ValidateRef(_ secrets.Store, r secrets.Ref) error {
	_ = []any{r.Scheme, r.Store, r.Mount, r.Path, r.Key, r.Version, r.VersionID}
	if r.Pinned() {
		return errors.New("compat refs are never pinned")
	}
	return nil
}

func (secretKind) Fetch(ctx context.Context, s secrets.Store, r secrets.Ref, auth secrets.Auth) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, secrets.FetchTimeout)
	defer cancel()
	if _, err := secrets.ParseRef(r.String()); err != nil {
		return nil, err
	}
	_, _ = secrets.LookupScheme(r.Scheme)
	_, _ = secrets.Lookup(s.Kind)
	_ = secrets.Kinds()
	if _, _, err := auth.Login(ctx, s); err != nil {
		return nil, err
	}
	if d, ok := auth.(secrets.Dialer); ok {
		if _, err := d.DialContext(ctx, "tcp", s.Address); err != nil {
			return nil, secrets.ErrUnavailable
		}
	}
	w, ok := auth.(secrets.WorkloadIdentity)
	if !ok {
		return nil, secrets.ErrUnavailable
	}
	if _, _, err := w.JWT(ctx, s); err != nil {
		return nil, err
	}
	if _, err := w.Certificate(ctx, s); err != nil {
		return nil, err
	}
	return nil, secrets.ErrNotFound
}

func (k secretKind) Refetch(ctx context.Context, s secrets.Store, r secrets.Ref, auth secrets.Auth, hint secrets.RetryHint) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, secrets.RefetchTimeout)
	defer cancel()
	_ = hint.Rejected
	return k.Fetch(ctx, s, r, auth)
}

func (k secretKind) FetchBatch(ctx context.Context, s secrets.Store, refs []secrets.Ref, auth secrets.Auth) []secrets.Result {
	out := make([]secrets.Result, len(refs))
	for i, r := range refs {
		v, err := k.Fetch(ctx, s, r, auth)
		out[i] = secrets.Result{Value: v, Err: err}
	}
	return out
}
