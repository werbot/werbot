//go:build unix

package app

import (
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
)

const (
	switchOrg  = "/werbot.v1.AuthService/SwitchOrganization"
	listEvents = "/werbot.v1.AuditService/ListEvents"
)

// supportE2E is a stack with an email server, whose organization, of alice, is the
// customer of sam. sam has an SSH key, and the customer the resource box.
type supportE2E struct {
	*supportRPC
	st    *stack
	mail  *mailbox
	key   gossh.Signer // of sam
	login string
	box   uuid.UUID
}

func startSupportE2E(t *testing.T) *supportE2E {
	t.Helper()
	mail, vars := startMailbox(t)
	st, hc := startStackEnv(t, func(string) map[string]string { return vars })
	org := st.orgID(t)
	srv := &supportServer{lifeServer: &lifeServer{base: st.url, pool: st.pool, sys: st.sys}, other: dbtest.NewFullTenant(t, st.pool, "other"), owner: hc,
		customer: dbtest.Tenant{ID: org, Owner: uuid.MustParse(st.alice), Admin: dbtest.User(t, st.pool, org, principal.RoleAdmin), Member: dbtest.User(t, st.pool, org, principal.RoleMember)}}
	srv.quiet(t, srv.other.ID)
	s := &supportE2E{supportRPC: newSupportRPC(t, srv), st: st, mail: mail, key: newSigner(t), box: st.sshReady(t, "box")}
	s.staff = s.sam
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT login FROM users WHERE id = $1", s.sam).Scan(&s.login))
	_, err := werbotv1connect.NewSSHKeyServiceClient(s.samHome, st.url).AddSSHKey(t.Context(),
		connect.NewRequest(&werbotv1.AddSSHKeyRequest{PublicKey: string(gossh.MarshalAuthorizedKey(s.key.PublicKey()))}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { // the sessions of sshReady have left their last rows
		return st.count(t, `SELECT count(*) FROM session s LEFT JOIN recording r ON r.session_id = s.id
			WHERE s.org_id = $1 AND (s.ended_at IS NULL OR r.final_hash IS NULL)`, org) == 0
	}, 20*time.Second, 20*time.Millisecond)
	return s
}

// granted is an access of sam, as an admin, that alice approved, the browser of sam inside, and a
// binding to box that the gateway knows.
func (s *supportE2E) granted(t *testing.T) (p supportPerson) {
	t.Helper()
	s.ok(t, s.samHome, requestAccess, askAdmin(s.customer.ID))
	p = supportPerson{user: s.sam, request: s.open(t)}
	s.ok(t, s.owner, approveSupport, byID(p.request))
	hc, answer := s.enter(t, s.home)
	require.NotNil(t, hc, answer)
	p.hc = hc
	s.st.bindSupport(t, p, s.box)
	require.Eventually(t, func() bool { return s.st.allowed(t, s.key, s.login+"+box") }, settle, 100*time.Millisecond)
	return p
}

// expireNow makes a run of support.expire that begins after this call. While the job of
// the run before is not marked as done yet, River takes no new one.
func expireNow(t *testing.T, svc *services) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		res, err := svc.Jobs.Insert(t.Context(), supportaccess.ExpireArgs{}, nil)
		require.NoError(t, err)
		if !res.UniqueSkippedAsDuplicate || res.Job.State == rivertype.JobStateAvailable {
			return
		}
		require.True(t, time.Now().Before(end), "the run before is still %s", res.Job.State)
	}
}

// ssh is an open shell of sam on box through the gateway at addr.
func (s *supportE2E) ssh(t *testing.T, addr string) *consoleClient {
	t.Helper()
	return consoleAs(t, s.st, addr, s.login+"+box", s.key)
}

func consoleAs(t *testing.T, s *stack, addr, user string, key gossh.Signer) *consoleClient {
	t.Helper()
	c, _, err := s.dial(addr, user, key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	cc := openConsole(t, c)
	cc.echoes("ready")
	return cc
}

// shorten moves the end of the access id to d from now and returns it.
func (s *supportE2E) shorten(t *testing.T, id uuid.UUID, d time.Duration) (end time.Time) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `WITH m AS (UPDATE membership SET expires_at = clock_timestamp() + make_interval(secs => $2)
			WHERE support_request_id = $1 RETURNING expires_at)
		UPDATE support_access_request r SET expires_at = m.expires_at FROM m WHERE r.id = $1 RETURNING r.expires_at`, id, d.Seconds()).Scan(&end))
	return end
}

// journal counts the events of org (nil: of the installation) with the mark of the
// access id by action, whoever acted.
func (s *supportRPC) journal(t *testing.T, org *uuid.UUID, id uuid.UUID) map[string]int {
	t.Helper()
	rows, err := s.sys.Query(t.Context(), `SELECT action, count(*) FROM audit_event WHERE org_id IS NOT DISTINCT FROM $1
		AND data->>'support_request_id' = $2 GROUP BY action`, org, id.String())
	require.NoError(t, err)
	out := map[string]int{}
	var action string
	var n int
	_, err = pgx.ForEachRow(rows, []any{&action, &n}, func() error { out[action] = n; return nil })
	require.NoError(t, err)
	return out
}

// untouched returns a check that nothing about orgs has changed since, but the sign-ins
// of the people and their second factor.
func (s *supportRPC) untouched(t *testing.T, orgs ...uuid.UUID) (check func()) {
	t.Helper()
	read := func() (all []map[string]string) {
		for _, org := range orgs {
			d := s.digest(t, org)
			delete(d, "user_session")
			delete(d, "mfa_verification")
			all = append(all, d)
		}
		return all
	}
	before := read()
	return func() {
		t.Helper()
		assert.Equal(t, before, read(), "another organization")
	}
}

// refused asks for request as hc and expects the message why.
func (s *lifeServer) refused(t *testing.T, hc *http.Client, request, body, why string) {
	t.Helper()
	code, got := s.ask(t, hc, request, body)
	assert.NotEqual(t, http.StatusOK, code, request)
	assert.Contains(t, got, why, request)
}
