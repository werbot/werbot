package gateway

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/sdk"
)

// TestGatewayLicenses: grants are zero before the first snapshot and after a
// snapshot without license (fail-closed); a snapshot's grants replace them.
func TestGatewayLicenses(t *testing.T) {
	l := NewLicenses()
	assert.Equal(t, sdk.Grant{}, l.Grant(sdk.FeatureSAML), "before the first snapshot")

	l.Set(&gatewayv1.LicenseGrants{Grants: map[string]*gatewayv1.Grant{
		"saml": {Enforce: true, Configure: true}, "ldap": {Enforce: true},
	}})
	assert.Equal(t, sdk.Grant{Enforce: true, Configure: true}, l.Grant(sdk.FeatureSAML))
	assert.Equal(t, sdk.Grant{Enforce: true}, l.Grant(sdk.FeatureLDAP))
	assert.Equal(t, sdk.Grant{}, l.Grant(sdk.FeatureSCIM), "a feature outside the license")

	l.Set(nil)
	assert.Equal(t, sdk.Grant{}, l.Grant(sdk.FeatureSAML), "a snapshot without license")

	var none *Licenses
	assert.Equal(t, sdk.Grant{}, none.Grant(sdk.FeatureSAML), "nil Licenses grants nothing")
	none.Set(&gatewayv1.LicenseGrants{}) // no panic
}

// TestSnapshotAppliesLicenses: a snapshot that compiles switches the grants
// with its Policy; one that does not compile leaves them.
func TestSnapshotAppliesLicenses(t *testing.T) {
	lic := NewLicenses()
	p := newPipeline(&fakeControl{connected: true}, Config{Licenses: lic}, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	c := &tunnelClient{log: slog.New(slog.DiscardHandler), changed: make(chan struct{}, 1), onSnapshot: p.snapshotApplied}
	saml := &gatewayv1.LicenseGrants{Grants: map[string]*gatewayv1.Grant{"saml": {Enforce: true, Configure: true}}}

	require.True(t, c.apply(&gatewayv1.Snapshot{Version: "v1", License: saml}))
	assert.Equal(t, sdk.Grant{Enforce: true, Configure: true}, lic.Grant(sdk.FeatureSAML))
	require.False(t, c.apply(&gatewayv1.Snapshot{Version: "v2", ClassRules: []*gatewayv1.ClassRule{{Pattern: "[", Classes: []string{"read"}}}}))
	assert.Equal(t, sdk.Grant{Enforce: true, Configure: true}, lic.Grant(sdk.FeatureSAML), "a snapshot that does not compile keeps the grants")
	require.True(t, c.apply(&gatewayv1.Snapshot{Version: "v3"}))
	assert.Equal(t, sdk.Grant{}, lic.Grant(sdk.FeatureSAML), "a snapshot without license")
}

// TestHeartbeatCarriesModules: every heartbeat reports Config.Modules.
func TestHeartbeatCarriesModules(t *testing.T) {
	f := &fakeControl{connected: true}
	p := newPipeline(f, Config{Modules: []string{"moderation", "pii"}}, slog.New(slog.DiscardHandler))
	p.spool = newTestSpool(t, f)
	t.Cleanup(p.stopNow)
	assert.Equal(t, []string{"moderation", "pii"}, p.heartbeat().GetModules())
	assert.Equal(t, []string{"moderation", "pii"}, p.heartbeat().GetModules())
}
