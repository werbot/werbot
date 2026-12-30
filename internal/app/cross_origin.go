package app

import (
	"net/http"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/relay"
)

// crossOrigin refuses cross-origin changing requests to next, the routes of
// the main server. It trusts the origins of both addresses users open: the
// web UI's, whose requests arrive through werbot web, and the server's. /mcp
// is served in front of it (withMCP): its guard checks Origin itself.
func crossOrigin(cfg config.Config, next http.Handler) (http.Handler, error) {
	return httpserver.CrossOrigin(next, relay.Origin(cfg.WebURL), relay.Origin(cfg.PublicURL))
}
