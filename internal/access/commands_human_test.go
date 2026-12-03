package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	_ "github.com/werbot/werbot/internal/connector/mysql"    // a type that runs queries (retry approvals)
	_ "github.com/werbot/werbot/internal/connector/postgres" // a type that runs queries (wait approvals)
	_ "github.com/werbot/werbot/internal/connector/ssh"      // a type that runs commands only
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// asType makes resource id of type typ.
func asType(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, typ string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), "UPDATE resource SET type = $2 WHERE id = $1", id, typ)
	require.NoError(t, err)
}

// requestCommand asks for in and returns the approval.
func requestCommand(t *testing.T, svc *access.Service, in access.CommandApprovalInput) access.Approval {
	t.Helper()
	a, err := svc.RequestCommandApproval(bg, in)
	require.NoError(t, err)
	return a
}

// A person rerunning a query on a resource whose type runs queries (retry
// approvals) gets the same approval while it is pending or approved within
// AgentApprovalReuse; the reused one moves to the asking instance.
func TestRequestCommandApprovalReusesHumanQuery(t *testing.T) {
	svc, pool, f, q, _ := newTestService(t)
	asType(t, pool, f.ResourceID, "mysql")
	in := commandInput(f)
	first := requestCommand(t, svc, in)
	assert.Equal(t, access.StatusPending, first.Status)
	q.Reset()

	again := in
	again.InstanceID = f.OtherInstanceID
	got := requestCommand(t, svc, again)
	assert.Equal(t, first.ID, got.ID, "pending: reused")
	assert.Equal(t, access.StatusPending, got.Status)
	assert.Equal(t, &f.OtherInstanceID, got.InstanceID, "the decision goes to the asking instance")
	assert.Empty(t, q.Sent(), "a reused approval mails no one")

	_, err := svc.Decide(bg, f.Principal(f.OwnerID), first.ID, true, "")
	require.NoError(t, err)
	got = requestCommand(t, svc, in)
	assert.Equal(t, first.ID, got.ID, "approved: reused")
	assert.Equal(t, access.StatusApproved, got.Status)

	_, err = pool.Exec(bg, "UPDATE approval SET decided_at = now() - interval '10 minutes 1 second' WHERE id = $1", first.ID)
	require.NoError(t, err)
	got = requestCommand(t, svc, in)
	assert.NotEqual(t, first.ID, got.ID, "approved past AgentApprovalReuse")
	assert.Equal(t, access.StatusPending, got.Status)
}

// The reuse of a person is bound to the requester, the text and the type of
// the resource; an agent run and a person never share an approval.
func TestRequestCommandApprovalHumanReuseScope(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	asType(t, pool, f.ResourceID, "mysql")
	in := commandInput(f)
	first := requestCommand(t, svc, in)
	fresh := func(in access.CommandApprovalInput, why string) {
		t.Helper()
		a := requestCommand(t, svc, in)
		assert.NotEqual(t, first.ID, a.ID, why)
		assert.Equal(t, access.StatusPending, a.Status, why)
	}
	other := in
	other.UserID = f.OtherMemberID
	fresh(other, "another person")
	other = in
	other.Command = "-- database: app\ndelete from orders"
	fresh(other, "another text")
	other = in
	other.ResourceID = dbtest.Resource(t, pool, f.OrgID, "db2", nil)
	asType(t, pool, other.ResourceID, "mysql")
	fresh(other, "another resource of the same type")
	other = in
	other.AgentRunID = agentRunOf(t, pool, f, f.MemberID, "a1")
	fresh(other, "an agent run of the same person")
	assert.Equal(t, first.ID, requestCommand(t, svc, in).ID, "the person still reuses their own")

	exec := in
	exec.ResourceID = dbtest.Resource(t, pool, f.OrgID, "srv", nil) // ssh: exec commands, no queries
	e1, e2 := requestCommand(t, svc, exec), requestCommand(t, svc, exec)
	assert.NotEqual(t, e1.ID, e2.ID, "a person's command on a resource without queries is never reused")
}

// PostgreSQL waits for approvals; a person rerunning an approved text there
// within AgentApprovalReuse reuses it too (Ruling R8): it is approved
// before, so the gateway does not wait again.
func TestRequestCommandApprovalHumanReusePostgres(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	asType(t, pool, f.ResourceID, "postgres")
	in := commandInput(f)
	first := requestCommand(t, svc, in)
	_, err := svc.Decide(bg, f.Principal(f.OwnerID), first.ID, true, "")
	require.NoError(t, err)
	got := requestCommand(t, svc, in)
	assert.Equal(t, first.ID, got.ID)
	assert.Equal(t, access.StatusApproved, got.Status)
}
