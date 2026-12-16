package app

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/gateway/mask"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/llm"
)

// explainLLM is identity's per-organization LLM client as an access.LLMSource.
// It reads s.Identity, which newServices sets after the access service.
type explainLLM struct{ s *services }

func (e explainLLM) LLM(ctx context.Context, orgID uuid.UUID) (llm.Client, bool, error) {
	return e.s.Identity.LLM(ctx, orgID)
}

// explainSecrets reveals the primary and agent_readonly credentials of
// resources for the explain masker (access.ExplainSecrets). An empty slot or
// a vault:// reference, which is returned unresolved, has no value to mask.
type explainSecrets struct{ c *credential.Service }

func (e explainSecrets) Secrets(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID) ([][]byte, error) {
	var out [][]byte
	for _, id := range resourceIDs {
		for _, slot := range []string{credential.SlotPrimary, credential.SlotAgentReadonly} {
			sec, err := e.c.Reveal(ctx, orgID, id, slot)
			if errors.Is(err, apperr.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if len(sec.Value) > 0 {
				out = append(out, sec.Value)
			}
		}
	}
	return out, nil
}

// explainMask masks secrets and the known secret patterns, whatever the
// resource's mask_output setting (access.Config.Mask).
func explainMask(p []byte, secrets [][]byte) []byte { return mask.Bytes(p, secrets, true) }
