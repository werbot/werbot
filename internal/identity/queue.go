package identity

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/identity/dbq"
)

// The queues of support_end_queue keep session starts that overlap from passing whoever
// changes or ends the access of a person: a start stands in them with others, a change
// alone, and nobody passes a waiter there. Lock order of everybody:
//
//  0. the queue of the requester (orgstate.QueueDecision, QueueRemoval): a decision about
//     support access, a new request or a sign-in (orgstate.SignIn) with others, the removal
//     of the right of an instance admin alone. It is the first lock of its transaction:
//     whoever waits there holds nothing. Somebody who accepts an invitation, sets a new
//     password or confirms an email address stands in no queue: each has a token that works
//     once, and has the account alone, where nobody passes a waiter;
//  1. the installation;
//  2. the queue of the account (QueueForDeletion), of several by id: a start, the deletion of
//     the account, or the purge of an organization;
//  3. the account;
//  4. the organization;
//  5. the queues of the organization: that of its changes (the nil UUID as the person), then
//     the owners and the member by id; of several organizations by org_id;
//  6. the memberships: the owners by id, then the member;
//  7. the support access request.
//
// Whoever has a queue of an organization may still change the account (NO KEY UPDATE), for a
// start has it KEY SHARE. Only the deletion of an account and a purge exclude that, and they
// stand in the queue of the account first. An owner who joins while the queues are taken is locked without
// a queue: the change waits for the starts of that owner, and nobody waits for the change in
// return.
//
// The changes of an organization pass one after the other, so one transaction can change
// several members of it in any order; of several organizations it goes by org_id. The
// exception is the role that the mapping of an identity provider or of a SCIM group sets
// (ApplyRoleMapping, SetExternalRole): it takes no queue and only waits for the row of the
// member, so session starts that overlap can hold it up. One case is
// left: the first change of such a transaction has the row of an owner who has just joined,
// and the second queues for them. If that owner starts a session between the two, PostgreSQL
// ends one of both as a deadlock.

// lockOwners is LockOrgOwners in the queue of the owners and of userID, whom the caller changes.
func lockOwners(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID) ([]uuid.UUID, error) {
	if err := st.QueueForChange(ctx, dbq.QueueForChangeParams{OrgID: orgID, UserID: userID}); err != nil {
		return nil, err
	}
	return st.LockOrgOwners(ctx, orgID)
}

// How long a change of members waits for a lock before it gives up the wait and its place
// (ChangingMembers).
const (
	// changeLockWait lets a change through the queue behind the session starts of a person,
	// or of an owner, on several servers.
	changeLockWait = 4 * time.Second
	// aloneLockWait is for what refers to the membership: an access request that asks a
	// vendor takes seconds, and any other one a moment.
	aloneLockWait = "500ms"
)

// lockAlone keeps everybody from the membership of userID, which the caller has locked
// (lockTarget, lockMember), also those who only refer to it: before it is deleted, or
// enabled, when nothing of an earlier time may appear any more. It waits aloneLockWait.
func lockAlone(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID) error {
	limit, err := st.SwapLockWait(ctx, aloneLockWait)
	if err != nil {
		return err
	}
	if err := st.LockMemberAlone(ctx, dbq.LockMemberAloneParams{OrgID: orgID, UserID: userID}); err != nil {
		return err
	}
	_, err = st.SwapLockWait(ctx, limit.Was)
	return err
}
