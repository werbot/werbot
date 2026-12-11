package identity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

// kindOnly is a connector that answers only Kind.
type kindOnly struct {
	sdk.AuthConnector
	kind string
}

func (k kindOnly) Kind() string { return k.kind }

func TestConnectorsAdd(t *testing.T) {
	c := NewConnectors()
	require.NoError(t, c.Add(kindOnly{kind: "saml"}), "positive control")
	got, ok := c.Get("saml")
	require.True(t, ok)
	assert.Equal(t, "saml", got.Kind())
	_, ok = c.Get("ldap")
	assert.False(t, ok)

	for _, k := range []string{"SAML", "", "1a", "a-b", strings.Repeat("a", 33)} {
		assert.EqualError(t, c.Add(kindOnly{kind: k}), `sdk: invalid auth connector kind "`+k+`"`, k)
	}
	for _, k := range []string{"oidc", "password"} {
		assert.EqualError(t, c.Add(kindOnly{kind: k}), `sdk: reserved auth connector kind "`+k+`"`, k)
	}
	assert.EqualError(t, c.Add(kindOnly{kind: "saml"}), `sdk: duplicate auth connector "saml"`)

	require.NoError(t, c.Add(kindOnly{kind: "ldap"}))
	require.NoError(t, c.Add(kindOnly{kind: "a_1"}))
	require.NoError(t, c.Add(kindOnly{kind: strings.Repeat("z", 32)}), "32 bytes is the longest kind")
	var kinds []string
	for _, a := range c.All() {
		kinds = append(kinds, a.Kind())
	}
	assert.Equal(t, []string{"a_1", "ldap", "saml", strings.Repeat("z", 32)}, kinds, "All is sorted by Kind")

	assert.Empty(t, New(nil, nil, Config{}).cfg.Connectors.All(), "nil Connectors in Config is empty")
}
