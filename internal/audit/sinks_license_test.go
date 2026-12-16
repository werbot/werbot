package audit_test

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// sinkMethods runs Create (of a new sink like in), Update, Reset, Test and
// Delete of sink s and returns their errors; Test's delivery failure is no
// error.
func sinkMethods(t *testing.T, e kindEnv, in, s audit.Sink) map[string]error {
	t.Helper()
	ctx := t.Context()
	in.Name += "-new"
	_, _, create := e.sinks.Create(ctx, e.admin(), in, "")
	_, update := e.sinks.Update(ctx, e.admin(), s, "")
	_, reset := e.sinks.Reset(ctx, e.admin(), s.ID, time.Now())
	_, test := e.sinks.Test(ctx, e.admin(), s.ID)
	del := e.sinks.Delete(ctx, e.admin(), s.ID)
	return map[string]error{"Create": create, "Update": update, "Reset": reset, "Test": test, "Delete": del}
}

// TestSinkLicenseGates (C15): without a grant of its feature a module sink
// can only be listed and deleted; with an expired license (Enforce without
// Configure) only listed, tested and deleted (an Update that only disables it:
// TestExpiredLicenseDisableOrDelete). Core kinds have no gate.
func TestSinkLicenseGates(t *testing.T) {
	for name, c := range map[string]struct {
		grant    sdk.Grant
		sentinel error
		text     string
		allowed  []string
	}{
		"no grant": {sdk.Grant{}, apperr.ErrPermissionDenied, "feature not licensed", []string{"Delete"}},
		"expired":  {sdk.Grant{Enforce: true}, apperr.ErrFailedPrecondition, "license expired", []string{"Test", "Delete"}},
	} {
		e := newKindEnv(t)
		mod := moduleSink("siem", `{"url": "https://siem.example.test"}`)
		stored, _, err := e.sinks.Create(t.Context(), e.admin(), mod, "")
		require.NoError(t, err)
		r := newReceiver(t)
		hook, _ := e.create(t, webhook("hook", r.srv.URL), "")
		*e.grant = c.grant

		for method, err := range sinkMethods(t, e, mod, stored) {
			if slices.Contains(c.allowed, method) {
				require.NoError(t, err, "%s: %s", name, method)
				continue
			}
			require.ErrorIs(t, err, c.sentinel, "%s: %s", name, method)
			assert.Contains(t, err.Error(), c.text, "%s: %s", name, method)
		}
		list, err := e.sinks.List(t.Context(), e.admin())
		require.NoError(t, err, name)
		assert.NotEmpty(t, list, name)
		for method, err := range sinkMethods(t, e, webhook("hook2", r.srv.URL), hook) {
			require.NoError(t, err, "%s: webhook %s", name, method)
		}
	}
	e := newKindEnv(t)
	*e.grant = sdk.Grant{}
	_, err := e.sinks.Test(t.Context(), e.admin(), uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound, "the sink is looked up first")
}
