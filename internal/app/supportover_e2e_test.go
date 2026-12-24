//go:build unix

package app

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
)

// supporter is a person of support who belongs to home, with every way into alice's
// organization: a browser session, an SSH key and a sign-in of the CLI.
type supporter struct {
	supportPerson
	home  uuid.UUID
	login string
	key   gossh.Signer
	cli   *http.Client
}

// supporter also may connect to resource.
func (s *stack) supporter(t *testing.T, svc *services, resource uuid.UUID) supporter {
	t.Helper()
	p := supporter{supportPerson: s.support(t), home: dbtest.Org(t, s.pool), key: newSigner(t)}
	_, err := s.sys.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", p.home, p.user)
	require.NoError(t, err)
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT login FROM users WHERE id = $1", p.user).Scan(&p.login))
	_, err = werbotv1connect.NewSSHKeyServiceClient(clientIn(t, s.sys, p.home, p.user), s.url).AddSSHKey(t.Context(),
		connect.NewRequest(&werbotv1.AddSSHKeyRequest{PublicKey: string(gossh.MarshalAuthorizedKey(p.key.PublicKey()))}))
	require.NoError(t, err)
	_, err = s.api.acc.CreateBinding(t.Context(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: p.user.String(), ResourceId: resource.String()}))
	require.NoError(t, err)
	p.cli = s.supportCLI(t, svc, p.supportPerson)
	return p
}

// supportCLI is a sign-in of the CLI as p in alice's organization. The code is approved
// in the provider: the server lets no support approve one.
func (s *stack) supportCLI(t *testing.T, svc *services, p supportPerson) *http.Client {
	t.Helper()
	keys, err := oauth.LoadKeys(t.Context(), s.pool, testServeOpts(t, config.Config{SecretKey: bytes.Repeat([]byte{1}, 32)}, s.pool).Box, nil)
	require.NoError(t, err)
	provider, err := oauth.New(s.pool, keys, svc.Identity, nil, oauth.Config{Issuer: s.url, WebURL: s.url})
	require.NoError(t, err)
	caller := principal.Principal{UserID: p.user, OrgID: s.orgID(t), Role: principal.RoleAdmin, AuthMethod: principal.AuthMethodCookie, SupportRequestID: &p.request}
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT id FROM user_session WHERE user_id = $1 AND org_id = $2", p.user, caller.OrgID).Scan(&caller.SessionID))
	var out syncBuffer
	profile, done := (*clientauth.Profile)(nil), make(chan error, 1)
	go func() {
		var err error
		profile, err = clientauth.Login(t.Context(), t.TempDir(), s.url, clientauth.LoginOptions{Device: true, Out: &out})
		done <- err
	}()
	require.Eventually(t, func() bool { return userCode.MatchString(out.String()) }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, provider.ApproveDeviceCode(t.Context(), caller, userCode.FindStringSubmatch(out.String())[1]))
	require.NoError(t, <-done)
	return profile.HTTPClient()
}

// enters says which ways into alice's organization are open to p.
func (p supporter) enters(t *testing.T, s *stack) map[string]bool {
	t.Helper()
	call := func(hc *http.Client) bool {
		_, err := werbotv1connect.NewResourceServiceClient(hc, s.url).ListAccessibleResources(t.Context(), connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
		if err != nil {
			require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "%v", err)
		}
		return err == nil
	}
	return map[string]bool{"browser": call(p.hc), "cli": call(p.cli), "ssh key": s.allowed(t, p.key, p.login+"+box")}
}

var (
	everyWay = map[string]bool{"browser": true, "cli": true, "ssh key": true}
	noWay    = map[string]bool{"browser": false, "cli": false, "ssh key": false}
)

// lostRight are the ways in which p loses the right to support others.
func (s *stack) lostRight(t *testing.T, svc *services) map[string]func(p supporter) error {
	t.Helper()
	return map[string]func(p supporter) error{
		"disabled at home": func(p supporter) error {
			return dbx.InOrg(t.Context(), s.pool, p.home, uuid.Nil, func(tx pgx.Tx) error {
				return svc.Identity.Deprovision(t.Context(), tx, p.home, p.user, identity.ReasonSCIM, "scim:e2e")
			})
		},
		"signed out by home": func(p supporter) error {
			return dbx.InOrg(t.Context(), s.pool, p.home, uuid.Nil, func(tx pgx.Tx) error {
				return svc.Identity.RevokeSessions(t.Context(), tx, p.home, p.user, identity.ReasonIdP)
			})
		},
		"password reset": func(p supporter) error {
			_, err := s.sys.Exec(t.Context(), `INSERT INTO one_time_token (token_hash, kind, user_id, email, expires_at)
				SELECT sha256(convert_to($2, 'UTF8')), 'password_reset', id, email, now() + interval '1 hour' FROM users WHERE id = $1`, p.user, p.login)
			if err != nil {
				return err
			}
			return svc.Identity.ResetPassword(t.Context(), p.login, "new correct horse")
		},
		"no instance admin": func(p supporter) error {
			_, err := s.sys.Exec(t.Context(), "UPDATE users SET instance_admin = false WHERE id = $1", p.user)
			return err
		},
	}
}

// requestStatus is the status of the request of p.
func (s *stack) requestStatus(t *testing.T, p supporter) (status string) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT status FROM support_access_request WHERE id = $1", p.request).Scan(&status))
	return status
}

// TestSupportOverAtOnce: whoever loses the right to support others is refused by the
// customer with the next request, in the browser, with the SSH key and with the CLI,
// and the running shell and web terminal end within TerminateMax. That is so with
// support.expire and without: at first its queue and that of the maintenance stand
// still. When only the maintenance does, the job closes the request.
func TestSupportOverAtOnce(t *testing.T) {
	s := startStack(t)
	box, svc := s.sshReady(t, "box"), s.services(t)
	expire := func() int {
		_, err := svc.Jobs.Insert(t.Context(), supportaccess.ExpireArgs{}, nil)
		require.NoError(t, err)
		return s.count(t, "SELECT count(*) FROM river_job WHERE kind = 'support.expire' AND state = 'available'")
	}
	run := func(t *testing.T, lose func(supporter) error) supporter {
		t.Helper()
		p := s.supporter(t, svc, box)
		require.Eventually(t, func() bool { return s.allowed(t, p.key, p.login+"+box") }, settle, 100*time.Millisecond)
		require.Equal(t, everyWay, p.enters(t, s), "control")
		shell := s.shell(t, p.key, p.login+"+box")
		web := dialWSAs(t, s.url, p.hc, "/api/terminal?resource=box&cols=100&rows=30")
		web.send("echo hi\r")
		web.expect("echo hi")
		live := map[string]uuid.UUID{"ssh": s.liveSession(t, "ssh", box), "web": s.liveSession(t, "web", box)}

		require.NoError(t, lose(p))
		lost := time.Now() // lose is more than the loss: a password reset also makes a hash
		assert.Equal(t, noWay, p.enters(t, s))
		closedWithin(t, shell, terminateWithin)
		web.closeStatus()
		for front, id := range live {
			endedAt, reason := s.sessionEndOf(t, id)
			assert.Contains(t, []string{"access_revoked", "terminated"}, reason, front)
			assert.Less(t, endedAt.Sub(lost), terminateWithin, front)
			t.Logf("%s ended after %v, %s", front, endedAt.Sub(lost).Round(time.Millisecond), reason)
		}
		return p
	}

	ways := s.lostRight(t, svc)
	require.NoError(t, svc.Jobs.QueuePause(t.Context(), jobs.QueueMaintenance, nil))
	require.NoError(t, svc.Jobs.QueuePause(t.Context(), jobs.QueueDefault, nil))
	for name, lose := range ways {
		t.Run(name+", the job is late", func(t *testing.T) {
			p := run(t, lose)
			assert.Equal(t, 1, expire(), "control: the job waits")
			assert.Equal(t, "active", s.requestStatus(t, p), "until the next run")
		})
	}
	require.NoError(t, svc.Jobs.QueueResume(t.Context(), jobs.QueueDefault, nil))
	t.Run("only the maintenance is late", func(t *testing.T) {
		p := run(t, ways["disabled at home"])
		expireNow(t, svc)
		require.Eventually(t, func() bool { return s.requestStatus(t, p) == "ended" }, 10*time.Second, 50*time.Millisecond)
	})
}
