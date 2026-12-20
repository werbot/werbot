package identity

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestCLIGrantDuringAccountDeletion: the approval and the exchange of a CLI
// login and a new agent profile lock the user before any row of the user, so
// the deletion of the account, which holds it, ends without a deadlock.
func TestCLIGrantDuringAccountDeletion(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	seedUser(t, s.pool, org, "olga", principal.RoleOwner)
	olga, _ := loginCtx(t, s.svc, "olga")
	type device struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	// Each returns what alice runs while the account is deleted.
	for name, prepare := range map[string]func(*testing.T, principal.Principal, device) func() error{
		"approval": func(_ *testing.T, alice principal.Principal, d device) func() error {
			return func() error { return s.prov.ApproveDeviceCode(context.Background(), alice, d.UserCode) }
		},
		"exchange": func(t *testing.T, alice principal.Principal, d device) func() error {
			require.NoError(t, s.prov.ApproveDeviceCode(t.Context(), alice, d.UserCode))
			return func() error {
				var tr cliTokens
				if s.postForm(t, "/oauth/token", url.Values{
					"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "client_id": {oauth.ClientCLI}, "device_code": {d.DeviceCode},
				}, &tr) == http.StatusOK {
					return nil
				}
				return errors.New(tr.Error)
			}
		},
		"agent profile": func(t *testing.T, alice principal.Principal, _ device) func() error {
			agent := dbtest.Agent(t, s.pool, org, alice.UserID, "ops")
			return func() error {
				_, _, err := s.prov.CreateAgentProfile(context.Background(), alice, agent, 0, "box")
				return err
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			id := seedUser(t, s.pool, org, "alice", principal.RoleMember)
			alice := sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, id, org))
			var d device
			s.postForm(t, "/oauth/device_authorization", url.Values{"client_id": {oauth.ClientCLI}, "scope": {"openid offline_access"}}, &d)
			op := prepare(t, alice, d)
			require.Error(t, lockedDuring(t, s.pool, op, "the deletion ends without a deadlock",
				func(tx pgx.Tx) error { return ensureDeletable(olga, newStore(tx), id) },
				func(tx pgx.Tx) error { _, err := s.svc.DeleteUser(olga, tx, "alice@example.com"); return err }))
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM cli_session WHERE user_id = $1", id))
		})
	}
}
