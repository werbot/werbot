package access

import (
	"context"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/access/dbq"
)

// Store is the persistence the use cases need.
type Store interface {
	CreateBinding(ctx context.Context, arg dbq.CreateBindingParams) (dbq.CreateBindingRow, error)
	DeleteBinding(ctx context.Context, arg dbq.DeleteBindingParams) (dbq.DeleteBindingRow, error)
	ListBindings(ctx context.Context, arg dbq.ListBindingsParams) ([]dbq.ListBindingsRow, error)

	ListApprovalPolicies(ctx context.Context, orgID uuid.UUID) ([]dbq.ListApprovalPoliciesRow, error)
	CreateApprovalPolicy(ctx context.Context, arg dbq.CreateApprovalPolicyParams) (dbq.CreateApprovalPolicyRow, error)
	UpdateApprovalPolicy(ctx context.Context, arg dbq.UpdateApprovalPolicyParams) (dbq.UpdateApprovalPolicyRow, error)
	DeleteApprovalPolicy(ctx context.Context, arg dbq.DeleteApprovalPolicyParams) (dbq.DeleteApprovalPolicyRow, error)
	CountPolicyRefs(ctx context.Context, arg dbq.CountPolicyRefsParams) (dbq.CountPolicyRefsRow, error)

	ListMembers(ctx context.Context, orgID uuid.UUID) ([]dbq.ListMembersRow, error)
	ListTargets(ctx context.Context, orgID uuid.UUID) ([]dbq.ListTargetsRow, error)
	CreateApproval(ctx context.Context, arg dbq.CreateApprovalParams) (dbq.Approval, error)
	GetApproval(ctx context.Context, arg dbq.GetApprovalParams) (dbq.Approval, error)
	GetApprovalState(ctx context.Context, arg dbq.GetApprovalStateParams) (dbq.GetApprovalStateRow, error)
	DecideApproval(ctx context.Context, arg dbq.DecideApprovalParams) (dbq.Approval, error)
	CancelApproval(ctx context.Context, arg dbq.CancelApprovalParams) (uuid.UUID, error)
	CreateGrants(ctx context.Context, arg dbq.CreateGrantsParams) ([]dbq.CreateGrantsRow, error)
	NotifyApprovalDecided(ctx context.Context, payload string) error
	ListApprovals(ctx context.Context, arg dbq.ListApprovalsParams) ([]dbq.ListApprovalsRow, error)
	ExpireApprovals(ctx context.Context) ([]dbq.ExpireApprovalsRow, error)
	DecidedCommands(ctx context.Context, arg dbq.DecidedCommandsParams) ([]dbq.Approval, error)
	ReuseCommandApproval(ctx context.Context, arg dbq.ReuseCommandApprovalParams) (dbq.Approval, error)
	ResourceType(ctx context.Context, arg dbq.ResourceTypeParams) (string, error)
	SetApprovalExplanation(ctx context.Context, arg dbq.SetApprovalExplanationParams) (int64, error)
	LockApproval(ctx context.Context, arg dbq.LockApprovalParams) (dbq.LockApprovalRow, error)
	InsertVote(ctx context.Context, arg dbq.InsertVoteParams) (int64, error)
	ListVotes(ctx context.Context, arg dbq.ListVotesParams) ([]dbq.ListVotesRow, error)
	ListApproversOf(ctx context.Context, arg dbq.ListApproversOfParams) ([]dbq.ListApproversOfRow, error)
	SetApprovalRule(ctx context.Context, arg dbq.SetApprovalRuleParams) error
	SetApprovalStep(ctx context.Context, arg dbq.SetApprovalStepParams) error
	ExpireApproval(ctx context.Context, arg dbq.ExpireApprovalParams) (dbq.Approval, error)
	ApprovalOrg(ctx context.Context, id uuid.UUID) (uuid.UUID, error)
	GetApprovalAnyOrg(ctx context.Context, id uuid.UUID) (dbq.GetApprovalAnyOrgRow, error)
	SetApprovalDuration(ctx context.Context, arg dbq.SetApprovalDurationParams) (int64, error)
	InsertApprovers(ctx context.Context, arg dbq.InsertApproversParams) ([]uuid.UUID, error)
	ResolveSubjects(ctx context.Context, arg dbq.ResolveSubjectsParams) ([]uuid.UUID, error)
	SetPolicyRule(ctx context.Context, arg dbq.SetPolicyRuleParams) (int64, error)
	GrantSettings(ctx context.Context, orgID uuid.UUID) (dbq.GrantSettingsRow, error)

	PlanRun(ctx context.Context, arg dbq.PlanRunParams) (dbq.PlanRunRow, error)
	ResourcesByName(ctx context.Context, arg dbq.ResourcesByNameParams) ([]dbq.ResourcesByNameRow, error)
	CreatePlanStep(ctx context.Context, arg dbq.CreatePlanStepParams) error
	ListPlanSteps(ctx context.Context, arg dbq.ListPlanStepsParams) ([]dbq.ListPlanStepsRow, error)
	MatchPlanStep(ctx context.Context, arg dbq.MatchPlanStepParams) (dbq.MatchPlanStepRow, error)

	ActiveGrants(ctx context.Context, orgID uuid.UUID) ([]dbq.ActiveGrantsRow, error)
	ListGrants(ctx context.Context, arg dbq.ListGrantsParams) ([]dbq.ListGrantsRow, error)
	GrantForUpdate(ctx context.Context, arg dbq.GrantForUpdateParams) (dbq.GrantForUpdateRow, error)
	RevokeGrant(ctx context.Context, arg dbq.RevokeGrantParams) error
	RevokeApprovalGrants(ctx context.Context, arg dbq.RevokeApprovalGrantsParams) ([]dbq.RevokeApprovalGrantsRow, error)
	ReviewGrant(ctx context.Context, arg dbq.ReviewGrantParams) error

	CreateLock(ctx context.Context, arg dbq.CreateLockParams) (dbq.Lock, error)
	DeleteLock(ctx context.Context, arg dbq.DeleteLockParams) (dbq.DeleteLockRow, error)
	ActiveLocks(ctx context.Context, orgID uuid.UUID) ([]dbq.Lock, error)
	ListLocks(ctx context.Context, orgID uuid.UUID) ([]dbq.Lock, error)
}
