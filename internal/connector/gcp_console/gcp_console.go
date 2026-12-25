// Package gcpconsole registers the "gcp_console" resource type: the Google
// Cloud console opened with a SAML assertion, without a gateway session.
package gcpconsole

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/console"
)

func init() {
	connector.Register(connector.Type{
		Name:      "gcp_console",
		Category:  connector.CategoryClouds,
		NewConfig: func() proto.Message { return &gcpconsolev1.Config{} },
		Validate:  Validate,
		Actions:   []string{"gcp_console.connect"},
		Level:     "L1",
	})
}

// Validate checks a *gcpconsolev1.Config (console.Validate) and sets its
// defaults: persistent, the attributes email and groups.
func Validate(m proto.Message) error {
	c, ok := m.(*gcpconsolev1.Config)
	if !ok {
		return fmt.Errorf("gcp_console: unexpected config type %T", m)
	}
	if len(c.GetAttributes()) == 0 {
		c.Attributes = map[string]string{"email": "email", "groups": "groups"}
	}
	return console.Validate(c.GetSpEntityId(), c.GetAcsUrl(), &c.NameIdFormat, c.GetAttributes())
}
