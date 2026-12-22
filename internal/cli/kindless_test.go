package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connectcli"
)

// A resource of a type without kinds (a cloud console) is opened in the web
// interface: ssh, connect and an agent run say so; a type with kinds and no
// gateway address still asks for the address.
func TestKindlessResourceAdvice(t *testing.T) {
	const advice = "resource gcp has no gateway session; open it in the web interface"
	h := newHarness(t)
	h.resources = append(h.resources, &werbotv1.AccessibleResource{Name: "gcp", Type: "gcp_console", Allowed: true},
		&werbotv1.AccessibleResource{Name: "pg", Type: "postgres", Kinds: []string{"stream"}, Allowed: true})
	for _, cmd := range []string{"ssh", "connect"} {
		require.EqualError(t, h.run(cmd, "gcp"), advice, cmd)
		require.EqualError(t, h.run(cmd, "pg"), "gateway address for pg is not set; ask an admin to set it on the Gateways page", cmd)
	}
	sel, specs, err := selectResources(h.resources, []string{"gcp"}) // serveRun of werbot agent run --resource gcp
	require.NoError(t, err)
	assert.Equal(t, []connectcli.Spec{{Resource: "gcp"}}, specs)
	_, _, err = sharedGateway(sel, specs)
	require.EqualError(t, err, advice)
}
