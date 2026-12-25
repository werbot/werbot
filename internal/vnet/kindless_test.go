//go:build linux || darwin

package vnet

import (
	"testing"

	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// A resource without kinds (a cloud console) gets no address.
func TestResourcesOfKindless(t *testing.T) {
	pg := res("pg", "stream")
	require.Equal(t, []Resource{pg}, resourcesOf([]*werbotv1.AccessibleResource{
		{Id: res("gcp").ID.String(), Name: "gcp", Type: "gcp_console", Allowed: true},
		{Id: pg.ID.String(), Name: "pg", Kinds: []string{"stream"}, Allowed: true},
	}))
}
