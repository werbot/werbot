package app

import (
	"context"
	"encoding/json"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// canModerate is the payload of the gateway call moderation.can_moderate
// and canModerateAnswer its answer.
type (
	canModerate struct {
		SessionID uuid.UUID `json:"session_id"`
		UserID    uuid.UUID `json:"user_id"`
	}
	canModerateAnswer struct {
		Moderated bool `json:"moderated"`
		Allowed   bool `json:"allowed"`
	}
)

var errModerationUnavailable = fmt.Errorf("moderation unavailable, try again later: %w", apperr.ErrUnavailable)

// sessionHandler is SessionService with the moderation check of the
// server's modules and this replica as the first target of moderate tickets.
func (s *services) sessionHandler() *session.SessionHandler {
	h := session.NewSessionHandler(s.Sessions, s.Recordings)
	h.Moderation, h.ReplicaID = moderationCheck(s), s.Relay.ID
	return h
}

// moderationCheck asks the gateway call moderation.can_moderate of the
// modules s.modules holds when called, as the organization (no pool, no
// instance). Without the call, or without its feature in the license and the
// plan of the organization (Unimplemented, PermissionDenied), the session is
// not moderated; any other failure, a bad answer included, is
// errModerationUnavailable: the caller refuses.
func moderationCheck(s *services) session.ModerationCheck {
	return func(ctx context.Context, orgID, sessionID, userID uuid.UUID) (bool, bool, error) {
		req, err := json.Marshal(canModerate{SessionID: sessionID, UserID: userID})
		if err != nil {
			return false, false, err
		}
		out, err := s.modules.Call(ctx, sdk.GatewayCaller{OrgID: orgID}, "moderation.can_moderate", req)
		if code := connect.CodeOf(err); err != nil && (code == connect.CodeUnimplemented || code == connect.CodePermissionDenied) {
			return false, false, nil
		}
		var a canModerateAnswer
		if err != nil || json.Unmarshal(out, &a) != nil {
			return false, false, errModerationUnavailable
		}
		return a.Moderated, a.Allowed, nil
	}
}
