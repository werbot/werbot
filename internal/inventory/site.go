package inventory

import (
	"google.golang.org/protobuf/proto"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector/site"
)

// checkSubdomain refuses a site whose subdomain (slug, else name) is no DNS
// label; other types pass. The error is an invalid argument.
func checkSubdomain(cfg proto.Message, name string) error {
	if c, ok := cfg.(*sitev1.Config); ok {
		if _, err := site.Subdomain(c, name); err != nil {
			return invalid("%s", err)
		}
	}
	return nil
}
