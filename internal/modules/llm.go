package modules

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/llm"
	"github.com/werbot/werbot/sdk"
)

// LLM is the organization's LLM endpoint with the masking of command
// explanations. It does not check the module grant: only licensed module
// code calls it.
func (m *module) LLM() sdk.LLM { return hostLLM{id: m.host.cfg.Identity, acc: m.host.cfg.Access} }

// hostLLM is sdk.LLM over the identity settings and the access masking.
type hostLLM struct {
	sdk.Implemented
	id  *identity.Service
	acc *access.Service
}

func (h hostLLM) Configured(ctx context.Context, orgID uuid.UUID) (string, bool, error) {
	c, ok, err := h.id.LLM(ctx, orgID)
	return c.Model, ok, err
}

func (h hostLLM) Chat(ctx context.Context, orgID uuid.UUID, msgs []sdk.LLMMessage, maxTokens int) (sdk.LLMReply, error) {
	c, ok, err := h.id.LLM(ctx, orgID)
	switch {
	case err != nil: // fail closed; the error names no setting value
		return sdk.LLMReply{}, fmt.Errorf("%w: %w", sdk.ErrLLMUnavailable, err)
	case !ok:
		return sdk.LLMReply{}, sdk.ErrLLMNotConfigured
	}
	in := make([]llm.Message, len(msgs))
	for i, msg := range msgs {
		in[i] = llm.Message(msg)
	}
	r, err := c.Complete(ctx, in, maxTokens)
	if err != nil {
		return sdk.LLMReply{}, llmError{err}
	}
	return sdk.LLMReply(r), nil
}

// llmError is an error of llm.Client.Complete, which never carries the
// response body, as sdk.ErrLLMUnavailable: errors.Is matches both
// sentinels, and the text names the sdk one once, then the cause.
type llmError struct{ err error }

func (e llmError) Error() string {
	return sdk.ErrLLMUnavailable.Error() + strings.TrimPrefix(e.err.Error(), llm.ErrUnavailable.Error())
}

func (e llmError) Unwrap() []error { return []error{sdk.ErrLLMUnavailable, e.err} }

func (h hostLLM) Mask(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID, text string) (string, error) {
	return h.acc.MaskForLLM(ctx, orgID, resourceIDs, text)
}

func (h hostLLM) ApprovalText(ctx context.Context, orgID, approvalID uuid.UUID) (string, error) {
	text, err := h.acc.ApprovalLLMText(ctx, orgID, approvalID)
	return text, sdkNotFound(err)
}
