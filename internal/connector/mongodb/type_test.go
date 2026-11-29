package mongodb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector"
)

func TestMongoTypeRegistered(t *testing.T) {
	ty, ok := connector.Lookup("mongodb")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryDatabases, ty.Category)
	assert.Equal(t, "L3", ty.Level)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Kinds)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Recorded)
	assert.Equal(t, connector.RecordQuerylog, ty.RecordFormat)
	assert.Equal(t, []connector.CredentialKind{connector.CredentialPassword, connector.CredentialClientCert}, ty.Credentials)
	assert.Equal(t, []string{"mongodb.connect", "mongodb.query"}, ty.Actions)
	assert.False(t, ty.ReadonlyPrimary)

	e, ok, err := ty.EndpointOf([]byte(`{"host":"m"}`))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, connector.Endpoint{Host: "m", Ports: []connector.PortRange{{Port: 27017}}}, e)
}

func TestMongoTypeValidate(t *testing.T) {
	c := &mongodbv1.Config{Host: "m"}
	require.NoError(t, Validate(c))
	assert.Equal(t, DefaultAuthDB, c.GetAuthDb(), "auth_db empty becomes admin")
	assert.EqualValues(t, DefaultPort, c.GetPort())
	assert.Equal(t, "verify-full", c.GetTlsMode())

	good := &mongodbv1.Config{Host: "m", Port: 27018, ReplicaSet: "rs0", AuthDb: "users", TlsMode: "disable",
		AllowedDatabases: []string{"app_*"}, SecretTables: []string{"app.secret_*"}, Username: "app", AgentUsername: "ro"}
	require.NoError(t, Validate(good))
	assert.Equal(t, "users", good.GetAuthDb())

	for name, tc := range map[string]struct {
		mod   func(*mongodbv1.Config)
		field string
	}{
		"empty host":           {func(c *mongodbv1.Config) { c.Host = "" }, "host"},
		"port 70000":           {func(c *mongodbv1.Config) { c.Port = 70000 }, "port"},
		"tls_mode require":     {func(c *mongodbv1.Config) { c.TlsMode = "require" }, "tls_mode"},
		"verify-ca no ca_pem":  {func(c *mongodbv1.Config) { c.TlsMode = "verify-ca" }, "tls_mode"},
		"secret without dot":   {func(c *mongodbv1.Config) { c.SecretTables = []string{"users"} }, "secret_tables"},
		"bad secret glob":      {func(c *mongodbv1.Config) { c.SecretTables = []string{"a.["} }, "secret_tables"},
		"65 secret globs":      {func(c *mongodbv1.Config) { c.SecretTables = make([]string, 65) }, "secret_tables"},
		"bad allowed glob":     {func(c *mongodbv1.Config) { c.AllowedDatabases = []string{"["} }, "allowed_databases"},
		"65 allowed globs":     {func(c *mongodbv1.Config) { c.AllowedDatabases = make([]string, 65) }, "allowed_databases"},
		"long allowed glob":    {func(c *mongodbv1.Config) { c.AllowedDatabases = []string{strings.Repeat("g", 257)} }, "allowed_databases"},
		"auth_db with space":   {func(c *mongodbv1.Config) { c.AuthDb = "a b" }, "auth_db"},
		"username 257":         {func(c *mongodbv1.Config) { c.Username = strings.Repeat("u", 257) }, "username"},
		"agent username space": {func(c *mongodbv1.Config) { c.AgentUsername = "a b" }, "agent_username"},
	} {
		c := &mongodbv1.Config{Host: "m"}
		tc.mod(c)
		err := Validate(c)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.field, name)
	}
	assert.Error(t, Validate(wrapperspb.String("x")))
}
