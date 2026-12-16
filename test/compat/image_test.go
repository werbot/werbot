package compat

import "testing"

// TestGatewayImage: gw1 and gw2 run the core release of COMPAT_FROM unless
// GATEWAY_IMAGE names another image (compat-ee: the previous EE release).
func TestGatewayImage(t *testing.T) {
	t.Setenv("GATEWAY_IMAGE", "")
	if got := gatewayImage("v1.1.0"); got != "ghcr.io/werbot/werbot:v1.1.0" {
		t.Fatalf("default: %s", got)
	}
	t.Setenv("GATEWAY_IMAGE", "ghcr.io/werbot/werbot-ee:v1.1.0")
	if got := gatewayImage("v1.1.0"); got != "ghcr.io/werbot/werbot-ee:v1.1.0" {
		t.Fatalf("override: %s", got)
	}
}
