package access

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
)

var (
	errNoMasker = errors.New("access: explain masking is not configured")
	tagEscaper  = strings.NewReplacer("<", "&lt;", ">", "&gt;")
)

// explainPart is one untrusted text: a command, or the plan step Step (from 1).
type explainPart struct {
	Type, Text string
	Step       int
}

// tag wraps text, already escaped, in the untrusted_command tag of p.
func (p explainPart) tag(text string) string {
	step := ""
	if p.Step > 0 {
		step = fmt.Sprintf(` step="%d"`, p.Step)
	}
	return fmt.Sprintf(`<untrusted_command resource_type="%s"%s>%s</untrusted_command>`, p.Type, step, text)
}

// explainSource is what an explanation reads: the stored one, or the texts and their resources.
type explainSource struct {
	cached    string
	parts     []explainPart
	resources []uuid.UUID
}

// MaskForLLM masks text before it leaves for an LLM: Mask with the
// credential values of resourceIDs and the known secret patterns, then every
// Maskers entry in order. Any error returns no text.
func (s *Service) MaskForLLM(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID, text string) (string, error) {
	secrets, err := s.llmSecrets(ctx, orgID, resourceIDs)
	if err != nil {
		return "", err
	}
	return s.maskText(ctx, orgID, text, secrets)
}

// ApprovalLLMText is the text of approval approvalID of orgID as an LLM gets
// it (explainInput): "" for an access request, errNotFound when orgID has no
// such approval. Any masking error returns no text.
func (s *Service) ApprovalLLMText(ctx context.Context, orgID, approvalID uuid.UUID) (string, error) {
	src, err := s.approvalSource(ctx, orgID, approvalID)
	if err != nil || len(src.parts) == 0 {
		return "", err
	}
	return s.explainInput(ctx, orgID, src)
}

// approvalSource reads the texts of approval approvalID of orgID; none for
// an access request.
func (s *Service) approvalSource(ctx context.Context, orgID, approvalID uuid.UUID) (src explainSource, err error) {
	err = s.tx(ctx, orgID, uuid.Nil, func(st *dbq.Queries, _ pgx.Tx) error {
		row, err := st.GetApproval(ctx, dbq.GetApprovalParams{ID: approvalID, OrgID: orgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		a, err := toApproval(row)
		if err == nil {
			err = attachSteps(ctx, st, orgID, []*Approval{&a})
		}
		if err != nil || a.Kind == KindAccess {
			return err
		}
		src, err = explainParts(ctx, st, a)
		return err
	})
	return src, err
}

// explainParts are the texts of a, the command or every plan step, with the types of their resources.
func explainParts(ctx context.Context, st *dbq.Queries, a Approval) (explainSource, error) {
	var src explainSource
	types := map[uuid.UUID]string{}
	typeOf := func(id *uuid.UUID) (string, error) {
		if id == nil { // the resource was deleted
			return "unknown", nil
		}
		if t, ok := types[*id]; ok {
			return t, nil
		}
		t, err := st.ResourceType(ctx, dbq.ResourceTypeParams{OrgID: a.OrgID, ID: *id})
		types[*id], src.resources = t, append(src.resources, *id)
		return t, err
	}
	if a.Kind == KindCommand {
		t, err := typeOf(a.ResourceID)
		src.parts = []explainPart{{Type: t, Text: a.Command}}
		return src, err
	}
	for _, step := range a.Steps {
		t, err := typeOf(&step.ResourceID)
		if err != nil {
			return src, err
		}
		src.parts = append(src.parts, explainPart{Type: t, Text: step.Text, Step: step.Idx + 1})
	}
	return src, nil
}

// explainInput is the user message: each part masked (Mask with the secrets
// of its resources, then every Maskers entry), its angle brackets escaped,
// at most ExplainMaxInput bytes in all, inside its own untrusted_command tag.
func (s *Service) explainInput(ctx context.Context, orgID uuid.UUID, src explainSource) (string, error) {
	secrets, err := s.llmSecrets(ctx, orgID, src.resources)
	if err != nil {
		return "", err
	}
	tags := make([]string, 0, len(src.parts))
	budget := ExplainMaxInput
	for _, part := range src.parts {
		text, err := s.maskText(ctx, orgID, part.Text, secrets)
		if err != nil {
			return "", err
		}
		text = tagEscaper.Replace(text)
		cut := len(text) > budget
		if cut {
			text = strings.ToValidUTF8(text[:budget], "") + "[truncated]"
		}
		budget -= len(text)
		if tags = append(tags, part.tag(text)); cut {
			break
		}
	}
	return strings.Join(tags, "\n"), nil
}

// llmSecrets returns the credential values of resourceIDs; errNoMasker
// when Mask or Secrets is not configured.
func (s *Service) llmSecrets(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID) ([][]byte, error) {
	if s.cfg.Mask == nil || s.cfg.Secrets == nil {
		return nil, errNoMasker
	}
	return s.cfg.Secrets.Secrets(ctx, orgID, resourceIDs)
}

// maskText runs Mask, then every Maskers entry in order, over text.
func (s *Service) maskText(ctx context.Context, orgID uuid.UUID, text string, secrets [][]byte) (string, error) {
	out := string(s.cfg.Mask([]byte(text), secrets))
	for _, m := range s.cfg.Maskers {
		var err error
		if out, err = m(ctx, orgID, out); err != nil {
			return "", err
		}
	}
	return out, nil
}
