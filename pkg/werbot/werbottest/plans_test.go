package werbottest

import (
	"context"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/sdk"
)

// probe is the Host of the last server started: the grants a module gets.
var probe atomic.Value // sdk.Host

func init() {
	sdk.Register(sdk.Module{Name: "planprobe", Init: func(_ context.Context, h sdk.Host) error {
		probe.Store(h)
		return nil
	}})
}

func grant(t *testing.T, org uuid.UUID, f sdk.Feature) sdk.Grant {
	t.Helper()
	return probe.Load().(sdk.Host).Grant(t.Context(), org, f)
}

var fullGrant = sdk.Grant{Enforce: true, Configure: true}

// TestWerbottestPlans: a module of the server sees the plan of SetPlan as
// soon as SetPlan returns, and only for that organization.
func TestWerbottestPlans(t *testing.T) {
	var log syncWriter
	plans := &PlanMap{}
	s := Start(t, Options{Features: []sdk.Feature{sdk.FeatureSAML}, Plans: plans, Log: &log})
	other := s.NewOrg(t, "other").ID

	p, err := plans.Plan(t.Context(), other)
	require.NoError(t, err)
	assert.Equal(t, sdk.Plan{Features: sdk.Features(), State: sdk.PlanActive}, p, "no entry")
	require.Equal(t, fullGrant, grant(t, s.OrgID, sdk.FeatureSAML))
	require.Equal(t, fullGrant, grant(t, other, sdk.FeatureSAML))

	s.SetPlan(t, s.OrgID, sdk.Plan{})
	assert.Equal(t, sdk.Grant{}, grant(t, s.OrgID, sdk.FeatureSAML))
	assert.Equal(t, fullGrant, grant(t, other, sdk.FeatureSAML))

	s.SetPlan(t, s.OrgID, sdk.Plan{Features: []sdk.Feature{sdk.FeatureSAML}, State: sdk.PlanFrozen})
	assert.Equal(t, sdk.Grant{Enforce: true}, grant(t, s.OrgID, sdk.FeatureSAML))

	assert.Contains(t, log.String(), "server started")
	assert.NotContains(t, log.String(), markPrefix, "the lines of SetPlan stay out of Options.Log")

	// with every connection of Server.Pool taken SetPlan fails, not hangs
	for range s.Pool.Config().MaxConns {
		conn, err := s.Pool.Acquire(t.Context())
		require.NoError(t, err)
		defer conn.Release()
	}
	msg := failureOf(t, func(tb testing.TB) { s.SetPlan(tb, other, sdk.Plan{}) })
	assert.Contains(t, msg, "no plan of "+other.String()+" within 5s")
}

// TestWaitLicenseComparesFeatures: without Options.Plans the wait tells a
// license by its features.
func TestWaitLicenseComparesFeatures(t *testing.T) {
	s := Start(t, Options{Features: []sdk.Feature{sdk.FeatureSAML}})
	s.waitLicense(t, license.StatusValid, []string{"saml"}, time.Time{})

	msg := failureOf(t, func(tb testing.TB) { s.waitLicense(tb, license.StatusValid, []string{"ldap"}, time.Time{}) })
	assert.Contains(t, msg, "no license valid")
}

// TestSetLicenseWithPlan: with Options.Plans, SetLicense and DeleteLicense
// return once the server uses the license, also when the organization has
// fewer functions than it.
func TestSetLicenseWithPlan(t *testing.T) {
	s := Start(t, Options{Features: []sdk.Feature{sdk.FeatureSAML}, Plans: &PlanMap{}})
	other := s.NewOrg(t, "other").ID
	s.SetPlan(t, s.OrgID, sdk.Plan{Features: []sdk.Feature{sdk.FeatureSAML}})
	expires := time.Now().AddDate(1, 0, 0)

	s.SetLicense(t, []sdk.Feature{sdk.FeatureSAML, sdk.FeatureLDAP}, expires)
	assert.Equal(t, fullGrant, grant(t, other, sdk.FeatureLDAP))
	assert.Equal(t, sdk.Grant{}, grant(t, s.OrgID, sdk.FeatureLDAP))

	s.SetLicense(t, []sdk.Feature{sdk.FeatureSAML}, expires) // same status and expiry
	assert.Equal(t, sdk.Grant{}, grant(t, other, sdk.FeatureLDAP))
	assert.Equal(t, fullGrant, grant(t, other, sdk.FeatureSAML))

	// the wait tells a license by its expiry: one the server does not have
	// is not taken for the current one of the same status
	msg := failureOf(t, func(tb testing.TB) { s.waitLicense(tb, license.StatusValid, nil, expires) })
	assert.Contains(t, msg, "no license valid")

	s.DeleteLicense(t)
	assert.Equal(t, sdk.Grant{}, grant(t, other, sdk.FeatureSAML))
}

// failureTB records the failure of a helper in place of failing the test.
type failureTB struct {
	testing.TB
	msg string
}

func (f *failureTB) Errorf(format string, args ...any) { f.msg = fmt.Sprintf(format, args...) }
func (f *failureTB) Fatalf(format string, args ...any) { f.Errorf(format, args...); f.FailNow() }
func (f *failureTB) FailNow()                          { runtime.Goexit() }
func (f *failureTB) Helper()                           {}

// failureOf is what fn failed its test with.
func failureOf(t *testing.T, fn func(testing.TB)) string {
	t.Helper()
	tb := &failureTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(tb)
	}()
	<-done
	return tb.msg
}

type otherSource struct{ sdk.OrgPlans }

func TestSetPlanNeedsPlanMap(t *testing.T) {
	for _, s := range []*Server{{}, {plans: otherSource{}}} {
		msg := failureOf(t, func(tb testing.TB) { s.SetPlan(tb, uuid.New(), sdk.Plan{}) })
		assert.Contains(t, msg, "SetPlan needs a *PlanMap in Options.Plans")
	}
}
