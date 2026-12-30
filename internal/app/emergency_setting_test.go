package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const updateSettings = "/werbot.v1.SettingsService/UpdateSettings"

// settingsOf are the settings of org and how many events say that they changed.
func (s *lifeServer) settingsOf(t *testing.T, org uuid.UUID) (settings string, events int) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT row_to_json(o)::text FROM org_setting o WHERE org_id = $1", org).Scan(&settings))
	return settings, countRows(t, s.sys, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'settings.update'", org)
}

// TestEmergencySettingWithoutActiveOrganization: on a built server an owner turns the
// emergency access of support off, and on again, and says how an MSP enters, also while the
// organization is suspended or its plan is frozen, with a fresh second factor and an event
// as always. Every other setting stays closed then, also beside one of these, and so are
// these to everybody else and in an organization that is being deleted.
func TestEmergencySettingWithoutActiveOrganization(t *testing.T) {
	const both = `{"settings": {"supportEmergencyAccess": "disabled", "requireMfa": "all"}, "updateMask": "`
	const emergencyOnly, otherOnly, beside = both + `supportEmergencyAccess"}`, both + `requireMfa"}`, both + `supportEmergencyAccess,requireMfa"}`
	const mspOnly, besideMSP = `{"settings": {"mspAccess": "standing"}, "updateMask": "mspAccess"}`, `{"settings": {"mspAccess": "standing", "requireMfa": "all"}, "updateMask": "mspAccess,requireMfa"}`
	s, src := startPlanServer(t)
	b := dbtest.NewTenant(t, s.pool, "b")
	src.set(b.ID, sdk.Plan{State: sdk.PlanActive})
	(&supportServer{lifeServer: s}).quiet(t, b.ID)
	dbtest.Unchanged(t, s.pool, b.ID)
	settingsB, _ := s.settingsOf(t, b.ID)
	active := dbtest.NewTenant(t, s.pool, "active")
	src.set(active.ID, sdk.Plan{State: sdk.PlanActive})
	for _, body := range []string{emergencyOnly, beside, mspOnly, besideMSP} {
		s.ok(t, s.freshClientIn(t, active.ID, active.Owner), updateSettings, body) // control
	}
	for _, c := range []struct {
		name, state string
		plan        sdk.PlanState
		open        bool // to the owner, for this setting
		refusal     string
	}{
		{"suspended", "state = 'suspended'", sdk.PlanActive, true, "organization suspended"},
		{"frozen", "state = 'active'", sdk.PlanFrozen, true, "organization frozen"},
		{"suspended-and-frozen", "state = 'suspended'", sdk.PlanFrozen, true, "organization suspended"},
		{"pending-deletion", "state = 'pending_deletion', purge_after = now() + interval '30 days'", sdk.PlanFrozen, false, "organization pending deletion"},
		{"purge", "state = 'pending_deletion', purge_after = now() + interval '30 days', purge_started_at = now()", sdk.PlanActive, false, "organization is being purged"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tn := dbtest.NewTenant(t, s.pool, c.name)
			src.set(tn.ID, sdk.Plan{State: c.plan})
			staff, request := dbtest.NewSupport(t, s.pool, tn)
			dbtest.GrantSupport(t, s.pool, request)
			owner := s.freshClientIn(t, tn.ID, tn.Owner)
			stale := clientIn(t, s.sys, tn.ID, tn.Owner)
			others := map[string]*http.Client{"admin": s.freshClientIn(t, tn.ID, tn.Admin), "member": s.freshClientIn(t, tn.ID, tn.Member), "support": s.freshClientIn(t, tn.ID, staff)}
			_, err := s.sys.Exec(t.Context(), "UPDATE organization SET "+c.state+" WHERE id = $1", tn.ID)
			require.NoError(t, err)

			settings, events := s.settingsOf(t, tn.ID)
			refused := func(who string, hc *http.Client, body, why string) {
				t.Helper()
				code, got := s.ask(t, hc, updateSettings, body)
				assert.NotEqual(t, http.StatusOK, code, "%s: %s", who, body)
				assert.Contains(t, got, why, "%s: %s", who, body)
				now, told := s.settingsOf(t, tn.ID)
				assert.Equal(t, []any{settings, events}, []any{now, told}, "%s: %s", who, body)
			}
			for who, hc := range others {
				refused(who, hc, emergencyOnly, c.refusal)
				refused(who, hc, mspOnly, c.refusal)
			}
			for _, body := range []string{otherOnly, beside, besideMSP, both + `"}`} {
				refused("owner", owner, body, c.refusal)
				refused("owner with an old second factor", stale, body, c.refusal)
			}
			if !c.open {
				refused("owner", owner, emergencyOnly, c.refusal)
				refused("owner", owner, mspOnly, c.refusal)
				return
			}
			refused("owner with an old second factor", stale, emergencyOnly, "mfa required")
			refused("owner with an old second factor", stale, mspOnly, "mfa required")
			for _, set := range []struct{ field, column, value string }{
				{"supportEmergencyAccess", "support_emergency_access", "disabled"}, {"supportEmergencyAccess", "support_emergency_access", "allowed"},
				{"mspAccess", "msp_access", "standing"}, {"mspAccess", "msp_access", "approval"},
			} {
				s.ok(t, owner, updateSettings, `{"settings": {"`+set.field+`": "`+set.value+`"}, "updateMask": "`+set.field+`"}`)
				var stored, told string
				require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT `+set.column+`, (SELECT data::text FROM audit_event
					WHERE org_id = $1 AND actor_user_id = $2 AND action = 'settings.update' ORDER BY id DESC LIMIT 1) FROM org_setting WHERE org_id = $1`, tn.ID, tn.Owner).Scan(&stored, &told))
				assert.Equal(t, set.value, stored)
				assert.JSONEq(t, `{"fields": ["`+set.column+`"], "`+set.column+`": "`+set.value+`"}`, told)
			}
		})
	}
	now, _ := s.settingsOf(t, b.ID)
	assert.Equal(t, settingsB, now)
}

// TestSettingsBehindGateWithoutGuard: a SettingsService that is mounted without
// orglife.GuardSettings changes nothing for an owner in a suspended organization or with a
// frozen plan, not even who enters it from outside.
func TestSettingsBehindGateWithoutGuard(t *testing.T) {
	pool, _ := dbtest.New(t)
	s := &lifeServer{pool: pool, sys: dbtest.SystemPool(t, pool)}
	h := identity.NewHandler(identity.New(pool, nil, identity.Config{}))
	for name, state := range map[string]string{"suspended": orgstate.Suspended, "frozen": orgstate.Active} {
		tn := dbtest.NewTenant(t, pool, name)
		owner := principal.Principal{UserID: tn.Owner, OrgID: tn.ID, Role: principal.RoleOwner, AuthMethod: principal.AuthMethodCookie, OrgState: state}
		update := func(field, value string, opts ...connect.HandlerOption) int {
			mux := http.NewServeMux()
			mux.Handle(werbotv1connect.NewSettingsServiceHandler(h, opts...))
			gated := orglife.Gate(mux, nil, func(context.Context, uuid.UUID) bool { return true }, slog.New(slog.DiscardHandler))
			req := httptest.NewRequestWithContext(principal.With(t.Context(), owner), http.MethodPost, updateSettings,
				strings.NewReader(`{"settings": {"`+field+`": "`+value+`"}, "updateMask": "`+field+`"}`))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			gated.ServeHTTP(res, req)
			return res.Code
		}
		settings, events := s.settingsOf(t, tn.ID)
		for field, value := range map[string]string{"supportEmergencyAccess": "disabled", "mspAccess": "standing", "maskOutput": "all"} {
			assert.Equal(t, http.StatusUnauthorized, update(field, value), "%s: %s", name, field)
		}
		now, told := s.settingsOf(t, tn.ID)
		assert.Equal(t, []any{settings, events}, []any{now, told}, name)
		assert.Equal(t, http.StatusOK, update("supportEmergencyAccess", "disabled", connect.WithInterceptors(orglife.GuardSettings())), "control: %s", name)
	}
}
