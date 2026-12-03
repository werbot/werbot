package elasticsearch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/connector"
)

func TestESTypeRegistered(t *testing.T) {
	ty, ok := connector.Lookup("elasticsearch")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryDatabases, ty.Category)
	assert.Equal(t, "L3", ty.Level)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Kinds)
	assert.Equal(t, []connector.Kind{connector.KindStream}, ty.Recorded)
	assert.Equal(t, connector.RecordQuerylog, ty.RecordFormat)
	assert.Equal(t, []connector.CredentialKind{connector.CredentialPassword, connector.CredentialAPIKey}, ty.Credentials)
	assert.Equal(t, []string{"elasticsearch.connect", "elasticsearch.query"}, ty.Actions)
	assert.False(t, ty.ReadonlyPrimary)
}

func TestESTypeValidate(t *testing.T) {
	for _, u := range []string{"http://es", "http://es/", "https://es:9243/", "http://[::1]:9200", "https://es.example.com"} {
		require.NoError(t, Validate(&elasticsearchv1.Config{Url: u}), u)
	}
	for name, u := range map[string]string{
		"empty": "", "ftp": "ftp://es", "userinfo": "https://u@es", "path": "http://es/x", "query": "http://es?a=b",
		"empty query": "http://es?", "fragment": "http://es#f", "no host": "http://", "port 0": "http://es:0",
		"port 70000": "http://es:70000", "no scheme": "es:9200", "opaque": "http:es", "encoded slash": "http://es/%2F",
	} {
		assert.Error(t, Validate(&elasticsearchv1.Config{Url: u}), name)
	}

	ty, _ := connector.Lookup("elasticsearch")
	for u, port := range map[string]uint16{"http://es": 9200, "https://es:9243/": 9243, "http://es:80": 80} {
		e, ok, err := ty.EndpointOf([]byte(`{"url":"` + u + `"}`))
		require.NoError(t, err, u)
		require.True(t, ok)
		assert.Equal(t, connector.Endpoint{Host: "es", Ports: []connector.PortRange{{Port: port}}}, e, u)
	}

	for name, c := range map[string]*elasticsearchv1.Config{
		"junk ca_pem":      {Url: "https://es", CaPem: "x"},
		"bad secret glob":  {Url: "http://es", SecretTables: []string{"["}},
		"username space":   {Url: "http://es", Username: "a b"},
		"agent username":   {Url: "http://es", AgentUsername: "a\tb"},
		"65 secret tables": {Url: "http://es", SecretTables: make([]string, 65)},
	} {
		assert.Error(t, Validate(c), name)
	}
	require.NoError(t, Validate(&elasticsearchv1.Config{Url: "http://es", SecretTables: []string{"secret-*"}, Username: "app", AgentUsername: "ro"}))
	assert.Error(t, Validate(wrapperspb.String("x")))
}
