// Package redis registers the "redis" resource type.
package redis

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	"github.com/werbot/werbot/internal/connector"
)

// TypeName is the registry name of the type.
const TypeName = "redis"

// DefaultPort is the port used when a *redisv1.Config has none.
const DefaultPort = 6379

const maxUser = 256

func init() {
	connector.Register(connector.Type{
		Name:            TypeName,
		Category:        connector.CategoryDatabases,
		NewConfig:       func() proto.Message { return &redisv1.Config{} },
		Validate:        Validate,
		Credentials:     []connector.CredentialKind{connector.CredentialPassword},
		Actions:         []string{"redis.connect", "redis.query"},
		Level:           "L3",
		Kinds:           []connector.Kind{connector.KindStream},
		Recorded:        []connector.Kind{connector.KindStream},
		RecordFormat:    connector.RecordQuerylog,
		Endpoint:        Endpoint,
		ReadonlyPrimary: true, // ACL GETUSER needs the primary user
	})
}

// Endpoint is the database host and port of a *redisv1.Config.
func Endpoint(m proto.Message) connector.Endpoint {
	c := m.(*redisv1.Config)
	return connector.HostPortEndpoint(c.GetHost(), c.GetPort(), DefaultPort)
}

// Validate checks a *redisv1.Config and sets its defaults: port 6379,
// tls_mode verify-full, record_values true. The error names the invalid field.
func Validate(m proto.Message) error {
	c, ok := m.(*redisv1.Config)
	if !ok {
		return fmt.Errorf("redis: unexpected config type %T", m)
	}
	if err := validateTarget(c); err != nil {
		return err
	}
	if !connector.ValidTLSMode(&c.TlsMode, c.GetCaPem()) {
		return errors.New("redis: invalid tls_mode or ca_pem")
	}
	if c.RecordValues == nil {
		c.RecordValues = proto.Bool(true)
	}
	return nil
}

// validateTarget checks host, port and user names and sets the default port.
// An empty username stands for the default Redis user.
func validateTarget(c *redisv1.Config) error {
	if err := connector.ValidTarget(TypeName, c.GetHost(), &c.Port, DefaultPort); err != nil {
		return err
	}
	if !connector.ValidLogin(c.GetUsername(), maxUser) {
		return errors.New("redis: invalid username")
	}
	if !connector.ValidLogin(c.GetAgentUsername(), maxUser) {
		return errors.New("redis: invalid agent_username")
	}
	return nil
}
