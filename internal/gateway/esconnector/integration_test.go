package esconnector

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/elastic/go-elasticsearch/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
)

// Accounts of the stand (deploy/e2e/databases/README.md): standAccounts
// creates the users and the role with the elastic superuser.
const (
	standAdmin    = "elastic"
	standAdminPW  = "password"
	standPassword = "werbot-stand-pw" //nolint:gosec // the stand's test-only account password
	standApp      = "werbot_app"      // superuser
	standAgent    = "werbot_agent"    // role werbot_read
)

// esStand is the url of the stand's Elasticsearch (WERBOT_TEST_ES); the test
// is skipped without it.
func esStand(t *testing.T) string {
	t.Helper()
	url := os.Getenv("WERBOT_TEST_ES")
	if url == "" {
		t.Skip("set WERBOT_TEST_ES (make e2e-databases) to test against Elasticsearch")
	}
	return strings.TrimSuffix(url, "/")
}

// standAccounts creates (again) the stand's users werbot_app and
// werbot_agent and the role werbot_read, and a new API key of the elastic
// user; it returns the key's encoded value. Nothing it reads is logged.
func standAccounts(t *testing.T, base string) string {
	t.Helper()
	admin(t, base, "PUT", "/_security/role/werbot_read",
		`{"cluster":["monitor"],"indices":[{"names":["*"],"privileges":["read","view_index_metadata"]}]}`)
	admin(t, base, "PUT", "/_security/user/"+standApp, `{"password":"`+standPassword+`","roles":["superuser"]}`)
	admin(t, base, "PUT", "/_security/user/"+standAgent, `{"password":"`+standPassword+`","roles":["werbot_read"]}`)
	var key struct{ Encoded string }
	require.NoError(t, json.Unmarshal(admin(t, base, "POST", "/_security/api_key", `{"name":"werbot-test"}`), &key))
	require.NotEmpty(t, key.Encoded)
	return key.Encoded
}

// admin sends one request as the elastic superuser; a status ≥ 300 fails
// the test without the body (it may hold a secret).
func admin(t *testing.T, base, method, path, body string) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
	require.NoError(t, err)
	req.SetBasicAuth(standAdmin, standAdminPW)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	if res.StatusCode >= 300 {
		t.Fatalf("%s %s: status %d", method, path, res.StatusCode)
	}
	return b
}

// client is a go-elasticsearch client of the gateway at addr, without
// credentials of its own.
func client(t *testing.T, addr string) *elasticsearch.Client {
	t.Helper()
	es, err := elasticsearch.New(elasticsearch.WithAddresses("http://" + addr))
	require.NoError(t, err)
	return es
}

// TestESClientsIntegration: go-elasticsearch v9 through the gateway to
// Elasticsearch 9 (WERBOT_TEST_ES): the product check passes, a person
// indexes, searches and bulk-writes; an agent's write is refused by the
// database (its role reads only); an API key logs in.
func TestESClientsIntegration(t *testing.T) {
	base := esStand(t)
	key := standAccounts(t, base)
	app := func(c *elasticsearchv1.Config) { c.Username = standApp }
	es := client(t, listenGW(t, base, app, passwordSecret(standPassword), gateway.SessionHooks{}))

	info, err := es.Info()
	require.NoError(t, err, "the product check passes")
	require.Equal(t, http.StatusOK, info.StatusCode)
	_ = info.Body.Close()
	res, err := es.Index("werbot-it", strings.NewReader(`{"msg":"hello"}`), es.Index.WithRefresh("true"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, res.StatusCode)
	_ = res.Body.Close()
	res, err = es.Search(es.Search.WithIndex("werbot-it"), es.Search.WithBody(strings.NewReader(`{"query":{"match":{"msg":"hello"}}}`)))
	require.NoError(t, err)
	var found struct {
		Hits struct{ Total struct{ Value int } }
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&found))
	_ = res.Body.Close()
	assert.Positive(t, found.Hits.Total.Value)
	bulk := `{"index":{"_index":"werbot-it"}}` + "\n" + `{"msg":"bulk"}` + "\n"
	res, err = es.Bulk(strings.NewReader(bulk), es.Bulk.WithRefresh("true"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()

	agent := gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxResultBytes: 1 << 20, MaxQueries: 100}}
	ro := func(c *elasticsearchv1.Config) { c.Username, c.AgentUsername = standApp, standAgent }
	aes := client(t, listenGW(t, base, ro, passwordSecret(standPassword), agent))
	res, err = aes.Index("werbot-it", strings.NewReader(`{"msg":"agent"}`))
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, res.StatusCode, "the database refuses the agent's write")
	assert.Empty(t, res.Header.Values("X-Werbot-Response"), "the refusal is the database's")
	_ = res.Body.Close()
	res, err = aes.Search(aes.Search.WithIndex("werbot-it"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()

	apiKey := gateway.Secret{Kind: string(connector.CredentialAPIKey), Value: []byte(key)}
	kes := client(t, listenGW(t, base, nil, apiKey, gateway.SessionHooks{}))
	info, err = kes.Info()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, info.StatusCode)
	_ = info.Body.Close()
}
