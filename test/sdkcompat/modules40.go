//go:build !windows

package main

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk"
)

// compat40 uses the services of stage 40: the organization's LLM with its
// token counts, the masking of text for it and the text of an approval;
// policy context providers, approval facts and View; session end hooks,
// sessions and their events, audit search and custom policy creation.
func init() {
	sdk.Register(sdk.Module{Name: "compat40", Features: []sdk.Feature{sdk.FeatureAIAssistant}, Init: initServer40})
}

func initServer40(ctx context.Context, h sdk.Host) error {
	if err := useApprovals40(ctx, h); err != nil {
		return err
	}
	if err := useSessions40(ctx, h); err != nil {
		return err
	}
	l := h.LLM()
	if _, ok, err := l.Configured(ctx, uuid.Nil); err != nil || !ok {
		return err
	}
	text, err := l.Mask(ctx, uuid.Nil, []uuid.UUID{uuid.Nil}, "text")
	if err != nil {
		return err
	}
	if _, err := l.ApprovalText(ctx, uuid.Nil, uuid.Nil); errors.Is(err, sdk.ErrNotFound) {
		return err
	}
	r, err := l.Chat(ctx, uuid.Nil, []sdk.LLMMessage{{Role: "user", Content: text}}, 10)
	if errors.Is(err, sdk.ErrLLMNotConfigured) || errors.Is(err, sdk.ErrLLMUnavailable) {
		return err
	}
	_ = sdk.LLMReply{Text: r.Text, Model: r.Model, PromptTokens: r.PromptTokens, CompletionTokens: r.CompletionTokens}
	return nil
}

// sessionHook40 is a session end hook of the module.
type sessionHook40 struct{}

func (sessionHook40) Feature() sdk.Feature { return sdk.FeatureAIAssistant }

func (sessionHook40) OnEnd(_ context.Context, _ pgx.Tx, s sdk.SessionInfo) error {
	_ = []any{s.ID, s.OrgID, s.ResourceID, s.UserID, s.AgentRunID, s.ResourceName, s.ResourceType, s.Kind, s.Command,
		s.EndReason, s.Classes, s.ResourceLabels, s.StartedAt, s.EndedAt, s.Queries, s.EventsComplete}
	return nil
}

func useSessions40(ctx context.Context, h sdk.Host) error {
	h.AddSessionHook(sessionHook40{})
	if _, err := h.Sessions().Get(ctx, uuid.Nil, uuid.Nil); !errors.Is(err, sdk.ErrNotFound) {
		return err
	}
	events, total, err := h.Sessions().Events(ctx, uuid.Nil, uuid.Nil, 10)
	if err != nil {
		return err
	}
	for _, e := range events {
		_ = []any{total, e.At, e.Kind, e.Text, e.Decision, e.Error, e.Classes, e.Tables, e.Rows}
	}
	rs, err := h.SearchAudit(ctx, sdk.AuditFilter{Action: "session", Actor: "admin", TargetType: "session", TargetID: "",
		From: time.Time{}, To: time.Time{}, Limit: 50})
	if err != nil {
		return err
	}
	for _, r := range rs {
		_ = []any{r.ID, r.ActorUserID, r.Action, r.ActorKind, r.ActorLogin, r.TargetType, r.TargetID, r.CreatedAt}
	}
	pol := h.Policy()
	if err := pol.Validate("forbid (principal, action, resource);"); errors.Is(err, sdk.ErrInvalidArgument) {
		return err
	}
	tx, err := h.DB().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = pol.CreateCustom(ctx, tx, sdk.CustomPolicyInput{Name: "compat", Cedar: "", Enabled: true, AuditData: map[string]any{}})
	return err
}

// policyContext40 is a policy context provider of the module.
type policyContext40 struct{}

func (policyContext40) Name() string         { return "compat40" }
func (policyContext40) Feature() sdk.Feature { return sdk.FeatureAIAssistant }

func (policyContext40) Approval(_ context.Context, a sdk.Approval) (map[string]any, error) {
	_ = []any{a.Classes, a.BreakGlass, a.ResourceLabels, a.RecentDenials, a.Risk, sdk.PolicyContextTimeout}
	return map[string]any{"risk": 0}, nil
}

func useApprovals40(ctx context.Context, h sdk.Host) error {
	h.AddPolicyContext(policyContext40{})
	if _, _, err := h.Approvals().View(ctx, uuid.Nil); !errors.Is(err, sdk.ErrNotFound) {
		return err
	}
	return nil
}
