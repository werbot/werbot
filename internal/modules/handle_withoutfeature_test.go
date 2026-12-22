package modules

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const (
	deleteProc = "/werbot.ee.v1.TestService/Delete"
	bothProc   = "/werbot.ee.v1.TestService/Both"
	badProc    = "/werbot.ee.v1.TestService/Bad"
)

// withoutFeatureConfig is the Config of a host with the procedures of
// withoutFeatureFile.
func withoutFeatureConfig(t *testing.T) Config {
	t.Helper()
	files, types := registerWithoutFeature(t)
	return Config{Mutating: MutatingProcedures(files, types), WithoutFeature: WithoutFeatureProcedures(files, types)}
}

// TestWithoutFeatureOption: a procedure with the option is served to an
// organization whose plan lacks the feature of the license; every other
// request is answered as without the option.
func TestWithoutFeatureOption(t *testing.T) {
	const (
		notLicensed = "feature not licensed"
		noAgents    = "not allowed for agent tokens"
		expired     = "license expired"
	)
	has, lacks, frozen, frozenLacks, unknown := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{has: planOf(sdk.FeatureSAML), lacks: planOf(sdk.FeatureLDAP),
		frozen: {Features: []sdk.Feature{sdk.FeatureSAML}, State: sdk.PlanFrozen}, frozenLacks: {State: sdk.PlanFrozen}})
	for _, org := range []uuid.UUID{has, lacks, frozen, frozenLacks} {
		_, known := plans.Get(t.Context(), org)
		require.True(t, known)
	}
	src.err = errors.New("source down") // unknown was never known
	user := func(org uuid.UUID) *principal.Principal {
		return &principal.Principal{UserID: uuid.New(), OrgID: org, Role: principal.RoleMember}
	}
	agent, run := user(lacks), user(lacks)
	agent.AgentID, run.RunID = new(uuid.New()), new(uuid.New())
	licensed := grants{sdk.FeatureSAML: full}

	for _, c := range []struct {
		name    string
		license grants
		caller  *principal.Principal // nil: none
		proc    string
		refused string // "": served
	}{
		{"feature in the plan", licensed, user(has), deleteProc, ""},
		{"feature in the plan, other method", licensed, user(has), getProc, ""},
		{"feature in the plan, both options", licensed, user(has), bothProc, ""},
		{"not in the plan", licensed, user(lacks), deleteProc, ""},
		{"not in the plan, expired license", grants{sdk.FeatureSAML: enforced}, user(lacks), deleteProc, ""},
		{"not in the plan, no option", licensed, user(lacks), getProc, notLicensed},
		{"not in the plan, mutating", licensed, user(lacks), setProc, notLicensed},
		{"not in the plan, both options", licensed, user(lacks), bothProc, notLicensed},
		{"not in the plan, unreadable option", licensed, user(lacks), badProc, notLicensed},
		{"not in the plan, trailing slash", licensed, user(lacks), deleteProc + "/", notLicensed},
		{"not in the plan, longer path", licensed, user(lacks), deleteProc + "/x", notLicensed},
		{"not in the plan, longer name", licensed, user(lacks), deleteProc + "X", notLicensed},
		{"not in the plan, other case", licensed, user(lacks), "/werbot.ee.v1.TestService/delete", notLicensed},
		{"not in the plan, agent id", licensed, agent, deleteProc, noAgents},
		{"not in the plan, run id", licensed, run, deleteProc, noAgents},
		{"no license", grants{}, user(lacks), deleteProc, notLicensed},
		{"no license, feature in the plan", grants{}, user(has), deleteProc, notLicensed},
		{"license of another feature", grants{sdk.FeatureLDAP: full}, user(lacks), deleteProc, notLicensed},
		{"no organization", licensed, user(uuid.Nil), deleteProc, notLicensed},
		{"no caller", licensed, nil, deleteProc, ""}, // a public path follows the license
		{"no caller, no license", grants{}, nil, deleteProc, notLicensed},
		{"frozen", licensed, user(frozen), deleteProc, ""},
		{"frozen, mutating", licensed, user(frozen), setProc, expired},
		{"frozen, both options", licensed, user(frozen), bothProc, expired},
		{"frozen, not in the plan", licensed, user(frozenLacks), deleteProc, ""},
		{"frozen, not in the plan, no option", licensed, user(frozenLacks), getProc, notLicensed},
		{"unknown plan", licensed, user(unknown), deleteProc, ""},
		{"unknown plan, mutating", licensed, user(unknown), setProc, expired},
		{"unknown plan, both options", licensed, user(unknown), bothProc, expired},
		{"unknown plan, no license", grants{}, user(unknown), deleteProc, notLicensed},
	} {
		t.Run(c.name, func(t *testing.T) {
			var served calls
			cfg := withoutFeatureConfig(t)
			cfg.Plans = plans
			mux := newTestHost(t, cfg, c.license, samlModule(&served))
			ctx := t.Context()
			if c.caller != nil {
				ctx = principal.With(ctx, *c.caller)
			}
			rec := serve(ctx, mux, http.MethodPost, c.proc, "application/json")
			if c.refused == "" {
				assert.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, 1, served.n)
				return
			}
			status, code := http.StatusForbidden, "permission_denied"
			if c.refused == expired {
				status, code = http.StatusBadRequest, "failed_precondition"
			}
			assertConnectError(t, rec, status, code, c.refused)
			assert.Zero(t, served.n, "handler not called")
		})
	}
}

// TestWithoutFeatureKeepsCaller: the handler gets the caller with its role
// and no grant, so it decides about roles as before and knows that it may
// only read or remove.
func TestWithoutFeatureKeepsCaller(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: {}})
	cfg := withoutFeatureConfig(t)
	cfg.Plans = plans
	var got principal.Principal
	var grant sdk.Grant
	mux := newTestHost(t, cfg, grants{sdk.FeatureSAML: full}, sdk.Module{Name: "a", Features: []sdk.Feature{sdk.FeatureSAML},
		Init: func(_ context.Context, h sdk.Host) error {
			h.Handle("/werbot.ee.v1.TestService/", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, _ = principal.From(r.Context())
				grant = h.Grant(r.Context(), got.OrgID, sdk.FeatureSAML)
			}))
			return nil
		}})
	for org, want := range map[uuid.UUID]sdk.Grant{a: full, b: {}} {
		caller := principal.Principal{UserID: uuid.New(), OrgID: org, Role: principal.RoleMember}
		require.Equal(t, http.StatusOK, serve(principal.With(t.Context(), caller), mux, http.MethodPost, deleteProc, "application/json").Code)
		assert.Equal(t, caller, got)
		assert.Equal(t, want, grant)
	}
}

// TestWithoutFeatureOpensConnectOnly: the option opens no HTTP path of the
// module, also when the set names one, and the grant that jobs, hooks, gateway
// calls and gateway parts ask stays empty.
func TestWithoutFeatureOpensConnectOnly(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: {}})
	cfg := withoutFeatureConfig(t)
	cfg.Plans, cfg.Grant = plans, grants{sdk.FeatureSAML: full}.fn
	const path = "/api/ee/a/x"
	cfg.WithoutFeature[path] = true
	var c calls
	h, mux := New(cfg, []sdk.Module{samlModule(&c)}), http.NewServeMux()
	require.NoError(t, h.Init(t.Context(), mux, nil))
	in := func(org uuid.UUID) context.Context { return as(t.Context(), org, uuid.New(), principal.RoleOwner) }

	require.Equal(t, http.StatusOK, serve(in(a), mux, http.MethodPost, path, "").Code, "positive control: A")
	require.Equal(t, http.StatusOK, serve(in(b), mux, http.MethodPost, deleteProc, "application/json").Code, "positive control: the option of B")
	require.Equal(t, 2, c.n)
	rec := serve(in(b), mux, http.MethodPost, path, "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "feature not licensed\n", rec.Body.String())
	assert.Equal(t, 2, c.n, "handler not called")

	assert.Equal(t, full, h.mods[0].orgGrant(t.Context(), a), "positive control: A")
	assert.Zero(t, h.mods[0].orgGrant(t.Context(), b))
	assert.Empty(t, h.Grants(t.Context(), b))
}

// TestWithoutFeatureEnrollmentRequired: a caller who must enroll a second
// factor first is refused also where the option opens the procedure.
func TestWithoutFeatureEnrollmentRequired(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: {}})
	adminA, adminB := dbtest.User(t, pool, a, principal.RoleAdmin), dbtest.User(t, pool, b, principal.RoleAdmin)
	cfg := withoutFeatureConfig(t)
	cfg.Plans = plans
	var c calls
	mux := newTestHost(t, cfg, grants{sdk.FeatureSAML: full}, samlModule(&c))

	require.Equal(t, http.StatusOK, serve(sessionCtx(t, pool, b, adminB, -1), mux, http.MethodPost, deleteProc, "application/json").Code,
		"positive control: require_mfa off")
	_, err := sys.Exec(t.Context(), "UPDATE org_setting SET require_mfa = 'admins' WHERE org_id = $1", b)
	require.NoError(t, err)
	assertConnectError(t, serve(sessionCtx(t, pool, b, adminB, -1), mux, http.MethodPost, deleteProc, "application/json"),
		http.StatusForbidden, "permission_denied", "mfa enrollment required")
	assert.Equal(t, 1, c.n, "handler not called")
	assert.Equal(t, http.StatusOK, serve(sessionCtx(t, pool, a, adminA, -1), mux, http.MethodPost, deleteProc, "application/json").Code,
		"the setting of B does not reach A")
}
