package access

import (
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

func parseID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid id: %w", apperr.ErrInvalidArgument)
	}
	return id, nil
}

// idString is the text of id; nil is empty.
func idString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// timestamp converts t; nil stays unset.
func timestamp(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func bindingToProto(b Binding) *werbotv1.Binding {
	out := &werbotv1.Binding{Id: b.ID.String(), SubjectType: b.SubjectType, SubjectId: b.SubjectID.String(),
		LabelSelector: b.LabelSelector, CreatedBy: b.CreatedBy.String(), CreatedAt: timestamppb.New(b.CreatedAt)}
	if b.ResourceID != nil {
		out.ResourceId = b.ResourceID.String()
	}
	for _, r := range b.Ports {
		out.Ports = append(out.Ports, &connectorv1.PortRange{Port: uint32(r.Port), EndPort: uint32(r.EndPort)})
	}
	return out
}

// hideText empties the texts of the command or plan of r, and says so when there were any.
func hideText(r *werbotv1.AccessRequest) {
	r.TextHidden = r.Command != "" || r.Explanation != "" || len(r.Steps) > 0 // a step has a text
	r.Command, r.Explanation = "", ""
	for _, st := range r.Steps {
		st.Text = ""
	}
}

func votesToProto(vs []Vote) []*werbotv1.ApprovalVote {
	out := make([]*werbotv1.ApprovalVote, 0, len(vs))
	for _, v := range vs {
		out = append(out, &werbotv1.ApprovalVote{UserId: v.UserID.String(), UserLogin: v.Login, Step: int32(v.Step), //nolint:gosec // a step is far below 2^31
			Decision: v.Decision, Via: v.Via, Comment: v.Comment, CreatedAt: timestamppb.New(v.CreatedAt)})
	}
	return out
}
