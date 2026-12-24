package supportaccess

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// seen is all that the customer a can read about the access: the members, the requests,
// the banner, the journal and the emails.
func (s *stand) seen(t *testing.T) string {
	t.Helper()
	p := owner(s.a.ID, s.a.Owner)
	members, invites, err := s.ids.ListMembers(principal.With(t.Context(), p))
	require.NoError(t, err)
	requests, err := s.svc.List(t.Context(), p, false, "")
	require.NoError(t, err)
	var banner []Active
	require.NoError(t, dbx.InOrg(t.Context(), s.pool, s.a.ID, s.a.Owner, func(tx pgx.Tx) (err error) {
		banner, err = s.svc.Active(t.Context(), tx, s.a.ID)
		return err
	}))
	journal := one[string](t, s, "SELECT json_agg(e)::text FROM audit_event e WHERE org_id = $1", s.a.ID)
	raw, err := json.Marshal([]any{members, invites, requests, banner, journal, s.mails(t), s.channels.events})
	require.NoError(t, err)
	return string(raw)
}

// TestLostRightWays: every service that takes the right away ends the access, and the
// journal of the customer says why. Nothing that the customer can read names the other
// organization, before the job has closed the request and after it, and the journal of
// that organization has its own event only. The person belongs to a second organization
// of their own, which takes nothing away.
func TestLostRightWays(t *testing.T) {
	deprovision := func(reason string) func(s *stand) error {
		return func(s *stand) error {
			return s.system(func(tx pgx.Tx) error {
				return s.ids.Deprovision(context.Background(), tx, s.home, s.staff, reason, "test:1")
			})
		}
	}
	for name, way := range map[string]struct {
		reason string
		lose   func(s *stand) error
	}{
		"SCIM":     {"requester_disabled", deprovision(identity.ReasonSCIM)},
		"SSF":      {"requester_disabled", deprovision(identity.ReasonSSF)},
		"provider": {"requester_disabled", deprovision(identity.ReasonIdP)},
		"inactive": {"requester_disabled", deprovision(identity.ReasonInactive)},
		"removed": {"requester_removed", func(s *stand) error {
			return s.ids.RemoveMember(s.as(one[uuid.UUID](t, s, "SELECT id FROM users WHERE name = 'Olaf'")), s.staff)
		}},
		"forced sign-out": {"requester_signed_out", func(s *stand) error {
			return s.system(func(tx pgx.Tx) error { return losses["signed out"](s, tx) })
		}},
		"refused by the provider": {"requester_signed_out", func(s *stand) error {
			return s.ids.RevokeUserSessions(context.Background(), s.home, s.staff, "idp")
		}},
		"password reset": {"requester_signed_out", func(s *stand) error { return s.resetPassword(t) }},
		"organization purged": {"requester_removed", func(s *stand) error {
			return s.system(func(tx pgx.Tx) error {
				_, err := tx.Exec(context.Background(), "DELETE FROM organization WHERE id = $1", s.home)
				return err
			})
		}},
		"no instance admin": {"requester_not_admin", func(s *stand) error {
			return s.system(func(tx pgx.Tx) error { return losses["no admin"](s, tx) })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLossStand(t)
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", dbtest.Org(t, s.pool), s.staff)
			r := s.active(t)
			const homeName = "Faraway Ltd"
			s.exec(t, "UPDATE organization SET name = $2 WHERE id = $1", s.home, homeName)
			inHome := func() int {
				return one[int](t, s, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND (action ~ 'support' OR data::text ~ 'support')", s.home)
			}
			_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
			require.NoError(t, err, "control")
			check := func(when string) {
				t.Helper()
				got := s.seen(t)
				require.Contains(t, got, r.ID.String(), "control: %s", when)
				assert.NotContains(t, got, s.home.String(), when)
				assert.NotContains(t, got, homeName, when)
				assert.Zero(t, inHome(), when)
			}
			check("before")
			events := len(s.events(t, &s.a.ID))
			require.NoError(t, way.lose(s))
			_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
			require.Error(t, err, "at once")
			assert.Equal(t, statusActive, s.now(t, r.ID).Status, "until the next run")
			assert.Contains(t, s.seen(t), way.reason, "the list of the members says why")
			check("at once")

			require.NoError(t, s.svc.Expire(t.Context()))
			check("closed")
			assert.Equal(t, []event{{"support_access.end", "system", "support_access_request", r.ID.String(), nil,
				map[string]any{"support_request_id": r.ID.String(), "requester_name": s.name, "reason": way.reason}}}, s.events(t, &s.a.ID)[events:])
			assert.Equal(t, "ended", s.now(t, r.ID).Status)
		})
	}
}
