package redis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	"github.com/werbot/werbot/internal/connector"
)

func TestRedisTypeRegistered(t *testing.T) {
	ty, ok := connector.Lookup("redis")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryDatabases, ty.Category)
	assert.Equal(t, "L3", ty.Level)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Kinds)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Recorded)
	assert.Equal(t, connector.RecordQuerylog, ty.RecordFormat)
	assert.Equal(t, []connector.CredentialKind{connector.CredentialPassword}, ty.Credentials)
	assert.Equal(t, []string{"redis.connect", "redis.query"}, ty.Actions)
	assert.True(t, ty.ReadonlyPrimary)
	assert.IsType(t, &redisv1.Config{}, ty.NewConfig())

	e, ok, err := ty.EndpointOf([]byte(`{"host":"r"}`))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, connector.Endpoint{Host: "r", Ports: []connector.PortRange{{Port: 6379}}}, e)
}

func TestRedisValidateDefaults(t *testing.T) {
	c := &redisv1.Config{Host: "r"}
	require.NoError(t, Validate(c))
	assert.EqualValues(t, DefaultPort, c.GetPort())
	assert.Equal(t, "verify-full", c.GetTlsMode())
	require.NotNil(t, c.RecordValues)
	assert.True(t, c.GetRecordValues(), "record_values unset becomes true")

	off := &redisv1.Config{Host: "r", Port: 6380, TlsMode: "disable", RecordValues: proto.Bool(false), AgentUsername: "ro"}
	require.NoError(t, Validate(off))
	assert.False(t, off.GetRecordValues(), "an explicit false stays")
	assert.EqualValues(t, 6380, off.GetPort())
}

func TestRedisValidate(t *testing.T) {
	for name, tc := range map[string]struct {
		mod   func(*redisv1.Config)
		field string
	}{
		"empty host":          {func(c *redisv1.Config) { c.Host = "" }, "host"},
		"port 70000":          {func(c *redisv1.Config) { c.Port = 70000 }, "port"},
		"tls_mode tls":        {func(c *redisv1.Config) { c.TlsMode = "tls" }, "tls_mode"},
		"tls_mode require":    {func(c *redisv1.Config) { c.TlsMode = "require" }, "tls_mode"},
		"verify-ca no ca_pem": {func(c *redisv1.Config) { c.TlsMode = "verify-ca" }, "tls_mode"},
		"junk ca_pem":         {func(c *redisv1.Config) { c.CaPem = "x" }, "ca_pem"},
		"username 257":        {func(c *redisv1.Config) { c.Username = strings.Repeat("u", 257) }, "username"},
		"username space":      {func(c *redisv1.Config) { c.Username = "a b" }, "username"},
		"agent username junk": {func(c *redisv1.Config) { c.AgentUsername = "a\tb" }, "agent_username"},
	} {
		c := &redisv1.Config{Host: "r"}
		tc.mod(c)
		err := Validate(c)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.field, name)
	}
	assert.Error(t, Validate(wrapperspb.String("x")))
}
