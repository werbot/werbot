package modules

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// linksConnector is a stubConnector with a link in each of orgs; its answers
// fail with err.
type linksConnector struct {
	stubConnector
	orgs []uuid.UUID
	err  error
}

func (c *linksConnector) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	var out []sdk.ExternalLink
	for _, org := range c.orgs {
		out = append(out, sdk.ExternalLink{Ref: sdk.IdPRef{OrgID: org}, Subject: org.String()})
	}
	return out, c.err
}

func (c *linksConnector) Finish(ctx context.Context, r *http.Request) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	ref, id, _ := c.stubConnector.Finish(ctx, r)
	id.Subject = "subject-text"
	return ref, id, c.err
}

func (c *linksConnector) Password(ctx context.Context, idpID uuid.UUID, login, password string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	ref, id, _ := c.stubConnector.Password(ctx, idpID, login, password)
	id.Subject = "subject-text"
	return ref, id, c.err
}

// TestConnectorByOrgPlan: a connector works for the organizations whose plan
// has its feature. Where the call names no organization the connector answers
// first; an identity of an organization without the feature is dropped then,
// and Begin and Recheck follow the license.
func TestConnectorByOrgPlan(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: planOf(sdk.FeatureLDAP)})
	var logs bytes.Buffer
	inner := &linksConnector{stubConnector: stubConnector{kind: "saml", feature: sdk.FeatureSAML}, orgs: []uuid.UUID{b, a, uuid.Nil, b}}
	conns, g := identity.NewConnectors(), grants{sdk.FeatureSAML: full, sdk.FeatureLDAP: full}
	var h sdk.Host
	newTestHost(t, Config{Connectors: conns, Plans: plans, Logger: slog.New(slog.NewTextHandler(&logs, nil))}, g,
		connectorModule(inner, &h, sdk.FeatureSAML, sdk.FeatureLDAP))
	c, ok := conns.Get("saml")
	require.True(t, ok)
	ctx, req := t.Context(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	logins := map[string]func() (sdk.IdPRef, sdk.ExternalIdentity, error){
		"Finish": func() (sdk.IdPRef, sdk.ExternalIdentity, error) { return c.Finish(ctx, req) },
		"Password": func() (sdk.IdPRef, sdk.ExternalIdentity, error) {
			return c.Password(ctx, uuid.New(), "login-text", "password-text")
		},
	}
	want := func(org uuid.UUID, granted bool) {
		t.Helper()
		inner.org = org
		for name, login := range logins {
			calls := inner.calls
			ref, id, err := login()
			assert.Equal(t, calls+1, inner.calls, "%s reaches the connector", name)
			if granted {
				require.NoError(t, err, name)
				assert.Equal(t, [2]any{org, "subject-text"}, [2]any{ref.OrgID, id.Subject}, name)
				continue
			}
			if name == "Password" {
				assert.Equal(t, sdk.ErrInvalidCredentials, err, "a right password is refused as a wrong one")
			} else {
				require.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
				assert.Equal(t, "feature not licensed", err.Error(), name)
			}
			assert.Zero(t, id, "%s: the identity is dropped", name)
			assert.Equal(t, uuid.Nil, ref.OrgID, name)
		}
	}

	list, err := c.List(ctx, a)
	require.NoError(t, err)
	assert.Len(t, list, 1, "positive control: A")
	calls := inner.calls
	list, err = c.List(ctx, b)
	require.NoError(t, err)
	assert.Empty(t, list, "B")
	assert.Equal(t, calls, inner.calls, "the connector is not asked for B")
	want(a, true)
	assert.Empty(t, logs.String(), "nothing is refused so far")
	want(b, false)
	assert.Equal(t, 1, strings.Count(logs.String(), "external login refused"), "one line, for the form only")
	assert.Contains(t, logs.String(), `kind=saml org_id=`+b.String()+"\n", "the kind and the organization, nothing after them")
	for _, secret := range []string{"login-text", "password-text", "subject-text"} {
		assert.NotContains(t, logs.String(), secret)
	}
	want(uuid.Nil, false) // an identity of no organization
	links, err := c.StaleLinks(ctx, time.Hour, 10)
	require.NoError(t, err)
	require.Len(t, links, 1, "the link of A only")
	assert.Equal(t, a, links[0].Ref.OrgID)
	require.NoError(t, c.Begin(ctx, uuid.New(), httptest.NewRecorder(), req), "Begin follows the license")
	_, err = c.Recheck(ctx, uuid.New(), "x")
	require.NoError(t, err, "Recheck follows the license")

	inner.err = errors.New("idp down")
	for name, login := range logins {
		ref, id, err := login()
		require.ErrorIs(t, err, inner.err, "%s: the error of the connector", name)
		assert.Equal(t, [2]any{uuid.Nil, ""}, [2]any{ref.OrgID, id.Subject}, name)
	}
	_, err = c.StaleLinks(ctx, time.Hour, 10)
	require.ErrorIs(t, err, inner.err, "StaleLinks: the error of the connector")
	inner.err = nil

	src.set(plans, b, planOf(sdk.FeatureSAML))
	want(b, true)
	src.set(plans, a, sdk.Plan{})
	want(a, false)
	want(b, true)
}

// TestConnectorCanceledLogin: a caller who gave up while the plan loads gets
// the answer of the plan, not of an unknown one.
func TestConnectorCanceledLogin(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML)})
	inner := &stubConnector{kind: "saml", feature: sdk.FeatureSAML}
	conns := identity.NewConnectors()
	var h sdk.Host
	newTestHost(t, Config{Connectors: conns, Plans: plans}, grants{sdk.FeatureSAML: full}, connectorModule(inner, &h, sdk.FeatureSAML))
	c, _ := conns.Get("saml")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for org, granted := range map[uuid.UUID]bool{a: true, b: false} {
		inner.org = org
		_, id, err := c.Password(ctx, uuid.New(), "u", "p")
		assert.Equal(t, granted, err == nil && id.Subject == "x")
	}
}

// TestStaleLinksStopsWithRun: once ctx ended no plan is asked for any more and
// the links that are left are dropped.
func TestStaleLinksStopsWithRun(t *testing.T) {
	a, b, late := uuid.New(), uuid.New(), uuid.New()
	ctx, stop := context.WithCancel(t.Context())
	var asked []uuid.UUID
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(planFunc(func(_ context.Context, org uuid.UUID) (sdk.Plan, error) {
		if asked = append(asked, org); org == b {
			stop()
		}
		return planOf(sdk.FeatureSAML), nil
	})))
	conns, inner := identity.NewConnectors(), &linksConnector{stubConnector: stubConnector{kind: "saml", feature: sdk.FeatureSAML}, orgs: []uuid.UUID{a, b, late, a}}
	var h sdk.Host
	newTestHost(t, Config{Connectors: conns, Plans: plans}, grants{sdk.FeatureSAML: full}, connectorModule(inner, &h, sdk.FeatureSAML))
	c, _ := conns.Get("saml")
	links, err := c.StaleLinks(ctx, time.Hour, 10)
	require.NoError(t, err)
	require.Len(t, links, 2, "a and b, whose plan was asked for before the run stopped")
	assert.Equal(t, []uuid.UUID{a, b}, asked)
}

// batchesConnector hands out one batch of links after the other.
type batchesConnector struct {
	stubConnector
	batches [][]uuid.UUID // of organizations
	asked   int
}

func (c *batchesConnector) StaleLinks(context.Context, time.Duration, int) (out []sdk.ExternalLink, _ error) {
	if c.asked++; c.asked <= len(c.batches) {
		for _, org := range c.batches[c.asked-1] {
			out = append(out, sdk.ExternalLink{Ref: sdk.IdPRef{OrgID: org}})
		}
	}
	return out, nil
}

// TestStaleLinksAfterOrgsWithoutPlan: a whole batch of organizations without the feature does
// not hide the links that come after it.
func TestStaleLinksAfterOrgsWithoutPlan(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{a: planOf(sdk.FeatureSAML), b: planOf(sdk.FeatureLDAP)})
	conns := identity.NewConnectors()
	inner := &batchesConnector{stubConnector: stubConnector{kind: "saml", feature: sdk.FeatureSAML}, batches: [][]uuid.UUID{{b, b}, {b}, {b, a}}}
	var h sdk.Host
	newTestHost(t, Config{Connectors: conns, Plans: plans}, grants{sdk.FeatureSAML: full}, connectorModule(inner, &h, sdk.FeatureSAML))
	c, _ := conns.Get("saml")
	links, err := c.StaleLinks(t.Context(), time.Hour, 2)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, a, links[0].Ref.OrgID)

	links, err = c.StaleLinks(t.Context(), time.Hour, 2)
	require.NoError(t, err)
	assert.Empty(t, links)
	assert.Equal(t, 4, inner.asked, "none are left: asked once")

	inner.asked, inner.batches = 0, slices.Repeat([][]uuid.UUID{{b}}, 50)
	links, err = c.StaleLinks(t.Context(), time.Hour, 2)
	require.NoError(t, err)
	assert.Empty(t, links)
	assert.Equal(t, 10, inner.asked, "an end also for a connector that always has more")
}
