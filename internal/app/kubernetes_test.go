package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/connector"
)

// The server knows the kubernetes type: internal/app links it.
func TestKubernetesTypeLinked(t *testing.T) {
	_, ok := connector.Lookup("kubernetes")
	assert.True(t, ok)
}
