package access

import "github.com/google/uuid"

// autoByCondition reports whether ms, the policies matching a new access
// request (not empty), approve it by themselves under the policy context
// attrs: each is auto or has an auto condition that holds. It returns the
// policies whose condition held. A policy with a module rule has no
// condition, so it keeps the request manual.
func (s *Service) autoByCondition(ms []ApprovalPolicy, attrs map[string]any) ([]uuid.UUID, bool) {
	var ids []uuid.UUID
	for _, p := range ms {
		switch {
		case p.Mode == ModeAuto:
		case p.AutoCondition != "" && s.conditionHolds(p.AutoCondition, attrs):
			ids = append(ids, p.ID)
		default:
			return nil, false
		}
	}
	return ids, len(ms) > 0
}
