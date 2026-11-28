package mysql

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/connector"
)

func TestMySQLTypeRegistered(t *testing.T) {
	ty, ok := connector.Lookup("mysql")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryDatabases, ty.Category)
	assert.Equal(t, "L3", ty.Level)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Kinds)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Recorded)
	assert.Equal(t, connector.RecordQuerylog, ty.RecordFormat)
	assert.Equal(t, []connector.CredentialKind{connector.CredentialPassword, connector.CredentialClientCert}, ty.Credentials)
	assert.Equal(t, []string{"mysql.connect", "mysql.query"}, ty.Actions)
	assert.IsType(t, &mysqlv1.Config{}, ty.NewConfig())
	a, ok := ty.QueryAction()
	assert.True(t, ok)
	assert.Equal(t, "mysql.query", a)
}

func TestMySQLValidateDefaults(t *testing.T) {
	c := &mysqlv1.Config{Host: "db", Username: "app"}
	require.NoError(t, Validate(c))
	assert.EqualValues(t, DefaultPort, c.GetPort())
	assert.Equal(t, tlsVerifyFull, c.GetTlsMode())
	require.NotNil(t, c.RecordParams, "record_params unset becomes set")
	assert.True(t, c.GetRecordParams())

	off := &mysqlv1.Config{Host: "db", Username: "app", Port: 3307, Database: "app", TlsMode: tlsVerifyCA, CaPem: testCA(t),
		RecordParams: proto.Bool(false), AllowedDatabases: []string{"app_*"}, SecretTables: []string{"app.secret_?"}, AgentUsername: "app_ro"}
	require.NoError(t, Validate(off))
	assert.EqualValues(t, 3307, off.GetPort())
	assert.Equal(t, tlsVerifyCA, off.GetTlsMode())
	assert.False(t, off.GetRecordParams(), "an explicit false stays")

	require.NoError(t, Validate(&mysqlv1.Config{Host: "::1", Username: "app", TlsMode: tlsDisable, CaPem: testCA(t)}))
	require.NoError(t, Validate(&mysqlv1.Config{Host: "db", Username: strings.Repeat("u", 80)}), "MariaDB users reach 80 bytes")
}

func TestMySQLValidate(t *testing.T) {
	ok := func() *mysqlv1.Config { return &mysqlv1.Config{Host: "db", Username: "app"} }
	for name, tc := range map[string]struct {
		mod   func(*mysqlv1.Config)
		field string
	}{
		"empty host":          {func(c *mysqlv1.Config) { c.Host = "" }, "host"},
		"host with space":     {func(c *mysqlv1.Config) { c.Host = "a b" }, "host"},
		"port 70000":          {func(c *mysqlv1.Config) { c.Port = 70000 }, "port"},
		"long database":       {func(c *mysqlv1.Config) { c.Database = strings.Repeat("d", 65) }, "database"},
		"tls_mode prefer":     {func(c *mysqlv1.Config) { c.TlsMode = "prefer" }, "tls_mode"},
		"tls_mode require":    {func(c *mysqlv1.Config) { c.TlsMode = "require" }, "tls_mode"},
		"verify-ca no ca_pem": {func(c *mysqlv1.Config) { c.TlsMode = "verify-ca" }, "ca_pem"},
		"junk ca_pem":         {func(c *mysqlv1.Config) { c.CaPem = "x" }, "ca_pem"},
		"long ca_pem":         {func(c *mysqlv1.Config) { c.CaPem = strings.Repeat("c", 65537) }, "ca_pem"},
		"bad glob":            {func(c *mysqlv1.Config) { c.AllowedDatabases = []string{"["} }, "allowed_databases"},
		"65 globs":            {func(c *mysqlv1.Config) { c.AllowedDatabases = make([]string, 65) }, "allowed_databases"},
		"long glob":           {func(c *mysqlv1.Config) { c.AllowedDatabases = []string{strings.Repeat("g", 65)} }, "allowed_databases"},
		"empty username":      {func(c *mysqlv1.Config) { c.Username = "" }, "username"},
		"username 81":         {func(c *mysqlv1.Config) { c.Username = strings.Repeat("u", 81) }, "username"},
		"username space":      {func(c *mysqlv1.Config) { c.Username = "a b" }, "username"},
		"bad secret glob":     {func(c *mysqlv1.Config) { c.SecretTables = []string{"["} }, "secret_tables"},
		"agent username 81":   {func(c *mysqlv1.Config) { c.AgentUsername = strings.Repeat("u", 81) }, "agent_username"},
		"agent username junk": {func(c *mysqlv1.Config) { c.AgentUsername = "a\tb" }, "agent_username"},
	} {
		c := ok()
		tc.mod(c)
		err := Validate(c)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.field, name)
	}
	assert.Error(t, Validate(wrapperspb.String("x")))
}

func TestMySQLEndpoint(t *testing.T) {
	ty, _ := connector.Lookup("mysql")
	e, ok, err := ty.EndpointOf([]byte(`{"host":"db","username":"app"}`))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, connector.Endpoint{Host: "db", Ports: []connector.PortRange{{Port: DefaultPort}}}, e)
	assert.True(t, e.Allow("db1", "db", 3306))
	assert.False(t, e.Allow("db1", "db", 3307))

	e = ty.Endpoint(&mysqlv1.Config{Host: "db", Port: 3307})
	assert.True(t, e.Allow("db", "db", 3307))
	assert.False(t, e.Allow("db", "db", 3306))
}

func testCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, NotBefore: time.Now(),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
