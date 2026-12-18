package access

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/sdk"
)

// sdkView is what modules see of an approval beyond its row; it is set only
// for the creation hooks and Approvals.Get.
type sdkView struct {
	title, url  string
	policyIDs   []uuid.UUID
	grantsUntil *time.Time
}

// requestTitle is the title of access request a, as the subject of its
// mail; "" for other kinds.
func requestTitle(a Approval, login, resource string) string {
	if a.Kind != KindAccess {
		return ""
	}
	return login + " requests access to " + resource
}

// setView fills what the creation hooks see of new access request a: every
// matching policy by name, its title, its URL and, once approved, the end of
// its grants (an approved request expires when they do).
func (s *Service) setView(e evaluator, a *Approval) {
	ms, _ := e.matches(*a)
	a.view = sdkView{title: requestTitle(*a, e.members[a.RequesterID].Login, e.resourceText(*a)), url: s.RequestURL(a.ID)}
	for _, p := range ms {
		a.view.policyIDs = append(a.view.policyIDs, p.ID)
	}
	if a.Status == StatusApproved {
		a.view.grantsUntil = &a.ExpiresAt
	}
}

// sdkOf is row as Approvals.Get returns it.
func (s *Service) sdkOf(row dbq.GetApprovalAnyOrgRow) (sdk.Approval, error) {
	a, err := toApproval(row.Approval)
	if err != nil {
		return sdk.Approval{}, err
	}
	resource := row.ResourceName
	if a.ResourceID == nil {
		resource = selectorText(a.Selector)
	}
	a.view = sdkView{title: requestTitle(a, row.RequesterLogin, resource), url: s.RequestURL(a.ID), grantsUntil: row.GrantsUntil}
	if a.PolicyID != nil {
		a.view.policyIDs = []uuid.UUID{*a.PolicyID}
	}
	return a.sdk(), nil
}

// RevokeGrants ends the live grants of approval approvalID of the caller's
// organization (Get); see RevokeApprovalGrants.
func (x sdkApprovals) RevokeGrants(ctx context.Context, approvalID uuid.UUID, reason, source string) (int, error) {
	a, err := x.Get(ctx, approvalID)
	if err != nil {
		return 0, err
	}
	n, err := x.s.RevokeApprovalGrants(ctx, a.OrgID, approvalID, reason, source)
	return n, sdkErr(err)
}
