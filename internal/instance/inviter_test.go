package instance_test

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
	"github.com/werbot/werbot/sdk"
)

// TestInstanceCreateOrganizationInviter: in a cloud the letter to the owner and
// member.invite of the new organization do not say which instance admin created it; the
// event of the installation does. Elsewhere all three name the admin.
func TestInstanceCreateOrganizationInviter(t *testing.T) {
	for name, tc := range map[string]struct {
		opts  werbottest.Options
		cloud bool
	}{
		"cloud":               {werbottest.Options{Features: []sdk.Feature{sdk.FeatureCloud}, Plans: &werbottest.PlanMap{}}, true},
		"enterprise":          {werbottest.Options{Features: []sdk.Feature{sdk.FeatureMSP}, Plans: &werbottest.PlanMap{}}, false},
		"community, no plans": {werbottest.Options{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			log := &syncBuffer{}
			tc.opts.Log = log
			srv := werbottest.Start(t, tc.opts)
			s := stand{Server: srv, log: log, api: werbotv1connect.NewInstanceServiceClient(srv.Client, srv.URL)}
			var admin string
			require.NoError(t, s.Pool.QueryRow(t.Context(), "SELECT name FROM users WHERE id = $1", s.OwnerID).Scan(&admin))
			own := s.events(t, &s.OrgID)

			res, err := s.api.CreateOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceCreateOrganizationRequest{
				Name: "Globex", OwnerEmail: "hank@example.test"}))
			require.NoError(t, err)
			id, err := uuid.Parse(res.Msg.GetOrganization().GetId())
			require.NoError(t, err)

			inviter := admin
			invite := event{Action: "member.invite", Actor: &s.OwnerID, ActorKind: "user", Data: map[string]any{"email": "hank@example.test", "role": "owner"}}
			if tc.cloud {
				inviter, invite.Actor, invite.ActorKind = "The operator of the server", nil, "system"
			}
			assert.Equal(t, []event{invite}, s.events(t, &id))
			assert.Zero(t, s.count(t, "audit_event WHERE org_id = $1 AND ip IS NOT NULL", id), "no address of the admin")
			assert.Contains(t, s.events(t, nil), by(s.OwnerID, "instance.org.create", "organization", id.String(),
				map[string]any{"org_id": id.String(), "name": "Globex"}), "the installation names the admin")
			assert.Equal(t, own, s.events(t, &s.OrgID), "nothing in the organization of the admin")

			s.inviteToken(t, "hank@example.test") // waits for the letter
			var letter string
			for line := range strings.Lines(log.String()) {
				if strings.Contains(line, `"to":"hank@example.test"`) {
					letter = line
				}
			}
			assert.Contains(t, letter, inviter+" invited you to Globex on Werbot", "subject")
			assert.Contains(t, letter, inviter+" invited you to join ", "text")
			assert.Equal(t, !tc.cloud, strings.Contains(letter, admin), "the name of the admin: %s", letter)
		})
	}
}
