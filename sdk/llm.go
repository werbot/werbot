package sdk

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// Errors of LLM.Chat; compare them with errors.Is.
var (
	// ErrLLMNotConfigured answers an organization without a base URL, a
	// model or a key.
	ErrLLMNotConfigured = errors.New("sdk: llm not configured")
	// ErrLLMUnavailable wraps every failure of the call: the LLM did not
	// answer in time, answered an error or answered nothing. The error
	// never carries the response body.
	ErrLLMUnavailable = errors.New("sdk: llm unavailable")
)

// LLMMessage is one chat message; Role is "system", "user" or "assistant".
type LLMMessage struct {
	Role, Content string
}

// LLMReply is a chat completion: the text of the first choice, the model
// that answered and the token counts the LLM reported in usage (0 when it
// reported none).
type LLMReply struct {
	Text, Model                    string
	PromptTokens, CompletionTokens int
}

// LLM is the LLM endpoint an organization configured for command
// explanations (base URL, model, key). The core does not check the module
// grant here: call it only from licensed handlers and background work.
type LLM interface {
	// Configured reports whether orgID has an LLM, and its model.
	Configured(ctx context.Context, orgID uuid.UUID) (model string, ok bool, err error)
	// Chat sends msgs at temperature 0 with at most maxTokens in the
	// answer. Errors: ErrLLMNotConfigured, ErrLLMUnavailable. Send only
	// text that Mask or ApprovalText returned.
	Chat(ctx context.Context, orgID uuid.UUID, msgs []LLMMessage, maxTokens int) (LLMReply, error)
	// Mask masks text before it leaves for an LLM: the credential values
	// of resourceIDs and the known secret patterns become [masked], then
	// the text maskers of the enforced modules run. Any error returns no
	// text: send nothing then.
	Mask(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID, text string) (string, error)
	// ApprovalText is the masked text of a command or plan approval of
	// orgID as command explanations send it: each command or plan step in
	// its own <untrusted_command resource_type="…"> tag (with step="<n>"
	// for a plan), "<" and ">" inside escaped, at most 8 KiB in all, then
	// "[truncated]". It is "" for an access request and ErrNotFound when
	// orgID has no such approval. It reads as the system, not as a user:
	// check the caller's rights to the approval first.
	ApprovalText(ctx context.Context, orgID, approvalID uuid.UUID) (string, error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
