package compat

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/version"
)

func TestParseRank(t *testing.T) {
	for in, want := range map[string]int{"": 1, "1": 1, "2": 2} {
		got, err := parseRank(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"0", "3", "-1", "x", "1.5"} {
		_, err := parseRank(in)
		assert.Error(t, err, in)
	}
}

func TestServerVersion(t *testing.T) {
	t.Setenv("COMPAT_SERVER_VERSION", "")
	assert.Equal(t, "dev", serverVersion())
	t.Setenv("COMPAT_SERVER_VERSION", "1.3.0")
	assert.Equal(t, "1.3.0", serverVersion())
}

func TestDefaultMinimum(t *testing.T) {
	for in, want := range map[string]string{"1.3.0": "1.1", "v1.3.0": "1.1", "1.2.7": "1.0", "1.1.0": "1.0", "2.0.0": "2.0"} {
		got, err := defaultMinimum(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"dev", "", "1"} {
		_, err := defaultMinimum(in)
		assert.Error(t, err, in)
	}
}

// TestRefusal pins the texts the compat tests look for in a gateway's log.
func TestRefusal(t *testing.T) {
	assert.Equal(t, "gateway version 1.0 unsupported, minimum 1.1", refusal("v1.0.0", "1.1"))
	assert.Equal(t, "gateway version 1.2 unsupported, minimum 1.3", refusal("1.2.0", "1.3.0"))
}

func TestPredatesRelay(t *testing.T) {
	for in, want := range map[string]bool{"1.1.1": true, "1.2.0": true, "v1.2.9": true, "1.3.0": false, "v1.3.1": false, "1.10.0": false, "2.0.0": false} {
		assert.Equal(t, want, predatesRelay(in), in)
	}
}

// TestStatusOfRank: the expected status of each rank is what the real policy
// of a 1.3 server says about a 1.2 (N-1) and a 1.1 (N-2) gateway (Ruling T2-a).
func TestStatusOfRank(t *testing.T) {
	policy := version.NewGatewayPolicy("1.3.0", "")
	for rank, want := range statusOfRank {
		gateway := fmt.Sprintf("1.%d.0", 3-rank)
		assert.Equal(t, want, string(policy.Status(gateway)), "gateway %s at rank N-%d", gateway, rank)
	}
	assert.Len(t, statusOfRank, 2)
}
