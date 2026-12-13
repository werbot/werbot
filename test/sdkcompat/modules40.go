//go:build !windows

package main

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// compat40 uses the services of stage 40: the organization's LLM with its
// token counts, the masking of text for it and the text of an approval.
func init() {
	sdk.Register(sdk.Module{Name: "compat40", Features: []sdk.Feature{sdk.FeatureAIAssistant}, Init: initServer40})
}

func initServer40(ctx context.Context, h sdk.Host) error {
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
