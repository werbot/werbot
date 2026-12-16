package compat

import (
	"cmp"
	"os"
)

// gatewayImage is the image of gw1 and gw2: GATEWAY_IMAGE when set
// (compat-ee: the previous EE release), else the core release from.
func gatewayImage(from string) string {
	return cmp.Or(os.Getenv("GATEWAY_IMAGE"), "ghcr.io/werbot/werbot:"+from)
}
