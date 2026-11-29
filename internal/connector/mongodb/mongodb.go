// Package mongodb registers the "mongodb" resource type.
package mongodb

import (
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// TypeName is the registry name of the type.
const TypeName = "mongodb"

// Defaults of a *mongodbv1.Config.
const (
	DefaultPort   = 27017
	DefaultAuthDB = "admin"
)

// Limits of a *mongodbv1.Config.
const (
	maxName = 256
	maxGlob = 256
)

func init() {
	connector.Register(connector.Type{
		Name:         TypeName,
		Category:     connector.CategoryDatabases,
		NewConfig:    func() proto.Message { return &mongodbv1.Config{} },
		Validate:     Validate,
		Credentials:  []connector.CredentialKind{connector.CredentialPassword, connector.CredentialClientCert},
		Actions:      []string{"mongodb.connect", "mongodb.query"},
		Level:        "L3",
		Kinds:        []connector.Kind{connector.KindStream},
		Recorded:     []connector.Kind{connector.KindStream},
		RecordFormat: connector.RecordQuerylog,
		Endpoint:     Endpoint,
	})
}

// Endpoint is the database host and port of a *mongodbv1.Config.
func Endpoint(m proto.Message) connector.Endpoint {
	c := m.(*mongodbv1.Config)
	port := uint16(c.GetPort()) //nolint:gosec // Validate caps the port at 65535
	if port == 0 {
		port = DefaultPort
	}
	return connector.Endpoint{Host: c.GetHost(), Ports: []connector.PortRange{{Port: port}}}
}

// Validate checks a *mongodbv1.Config and sets its defaults: port 27017,
// auth_db admin, tls_mode verify-full. The error names the invalid field.
func Validate(m proto.Message) error {
	c, ok := m.(*mongodbv1.Config)
	if !ok {
		return fmt.Errorf("mongodb: unexpected config type %T", m)
	}
	if err := validateTarget(c); err != nil {
		return err
	}
	if !connector.ValidTLSMode(&c.TlsMode, c.GetCaPem()) {
		return errors.New("mongodb: invalid tls_mode or ca_pem")
	}
	if !connector.ValidDatabaseGlobs(c.GetAllowedDatabases(), maxGlob) {
		return errors.New("mongodb: invalid allowed_databases")
	}
	if !validSecretTables(c.GetSecretTables()) {
		return errors.New("mongodb: invalid secret_tables")
	}
	return nil
}

// validateTarget checks host, port, auth_db and user names and sets the
// defaults. An empty username stands for a certificate-only login.
func validateTarget(c *mongodbv1.Config) error {
	if !connector.ValidHost(c.GetHost()) {
		return errors.New("mongodb: invalid host")
	}
	if c.GetPort() > 65535 {
		return errors.New("mongodb: invalid port")
	}
	if c.GetPort() == 0 {
		c.Port = DefaultPort
	}
	if !connector.ValidLogin(c.GetReplicaSet(), maxName) || !connector.ValidLogin(c.GetAuthDb(), maxName) {
		return errors.New("mongodb: invalid replica_set or auth_db")
	}
	if c.GetAuthDb() == "" {
		c.AuthDb = DefaultAuthDB
	}
	if !connector.ValidLogin(c.GetUsername(), maxName) {
		return errors.New("mongodb: invalid username")
	}
	if !connector.ValidLogin(c.GetAgentUsername(), maxName) {
		return errors.New("mongodb: invalid agent_username")
	}
	return nil
}

// validSecretTables reports whether every glob is a valid db.collection
// pattern (it holds a dot).
func validSecretTables(globs []string) bool {
	if sqlclass.ValidGlobs(globs) != nil {
		return false
	}
	for _, g := range globs {
		if !strings.Contains(g, ".") {
			return false
		}
	}
	return true
}
