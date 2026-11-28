// Package mysql registers the "mysql" resource type (MySQL and MariaDB).
package mysql

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// TypeName is the registry name of the type.
const TypeName = "mysql"

// Defaults and TLS modes of a *mysqlv1.Config.
const (
	DefaultPort   = 3306
	tlsDisable    = "disable"
	tlsVerifyCA   = "verify-ca"
	tlsVerifyFull = "verify-full"
)

// Limits of a *mysqlv1.Config: a MySQL schema name is at most 64 characters,
// a MariaDB user name at most 80.
const (
	maxName = 64
	maxUser = 80
)

func init() {
	connector.Register(connector.Type{
		Name:         TypeName,
		Category:     connector.CategoryDatabases,
		NewConfig:    func() proto.Message { return &mysqlv1.Config{} },
		Validate:     Validate,
		Credentials:  []connector.CredentialKind{connector.CredentialPassword, connector.CredentialClientCert},
		Actions:      []string{"mysql.connect", "mysql.query"},
		Level:        "L3",
		Kinds:        []connector.Kind{connector.KindStream},
		Recorded:     []connector.Kind{connector.KindStream},
		RecordFormat: connector.RecordQuerylog,
		Endpoint:     Endpoint,
	})
}

// Endpoint is the database host and port of a *mysqlv1.Config.
func Endpoint(m proto.Message) connector.Endpoint {
	c := m.(*mysqlv1.Config)
	port := uint16(c.GetPort()) //nolint:gosec // Validate caps the port at 65535
	if port == 0 {
		port = DefaultPort
	}
	return connector.Endpoint{Host: c.GetHost(), Ports: []connector.PortRange{{Port: port}}}
}

// Validate checks a *mysqlv1.Config and sets its defaults: port 3306,
// tls_mode verify-full, record_params true. The error names the invalid field.
func Validate(m proto.Message) error {
	c, ok := m.(*mysqlv1.Config)
	if !ok {
		return fmt.Errorf("mysql: unexpected config type %T", m)
	}
	if err := validateTarget(c); err != nil {
		return err
	}
	if !connector.ValidDatabaseGlobs(c.GetAllowedDatabases(), maxName) {
		return errors.New("mysql: invalid allowed_databases")
	}
	if err := validateTLS(c); err != nil {
		return err
	}
	if sqlclass.ValidGlobs(c.GetSecretTables()) != nil {
		return errors.New("mysql: invalid secret_tables")
	}
	if u := c.GetAgentUsername(); u != "" && !validUser(u) {
		return errors.New("mysql: invalid agent_username")
	}
	if c.RecordParams == nil {
		c.RecordParams = proto.Bool(true)
	}
	return nil
}

// validateTarget checks host, port, database and username and sets the
// default port.
func validateTarget(c *mysqlv1.Config) error {
	if !connector.ValidHost(c.GetHost()) {
		return errors.New("mysql: invalid host")
	}
	if c.GetPort() > 65535 {
		return errors.New("mysql: invalid port")
	}
	if c.GetPort() == 0 {
		c.Port = DefaultPort
	}
	if len(c.GetDatabase()) > maxName {
		return errors.New("mysql: invalid database")
	}
	if !validUser(c.GetUsername()) {
		return errors.New("mysql: invalid username")
	}
	return nil
}

// validUser reports whether u is 1–80 bytes without spaces or control characters.
func validUser(u string) bool {
	return u != "" && len(u) <= maxUser && !strings.Contains(u, " ") && !strings.ContainsFunc(u, unicode.IsControl)
}

// validateTLS checks tls_mode and ca_pem (required by verify-ca) and sets
// tls_mode verify-full when it is empty.
func validateTLS(c *mysqlv1.Config) error {
	if !slices.Contains([]string{"", tlsDisable, tlsVerifyCA, tlsVerifyFull}, c.GetTlsMode()) {
		return errors.New("mysql: invalid tls_mode")
	}
	if c.GetTlsMode() == "" {
		c.TlsMode = tlsVerifyFull
	}
	if !connector.ValidCAPEM(c.GetCaPem(), c.GetTlsMode() == tlsVerifyCA) {
		return errors.New("mysql: invalid ca_pem")
	}
	return nil
}
