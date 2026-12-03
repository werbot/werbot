package esconnector

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
)

// keyMarker is the agent's API key in these tests; it must never leak.
const keyMarker = "a2V5LWlkOndlcmJvdC1rZXktbWFya2Vy"

// securityES is a fake Elasticsearch answering _authenticate with auth,
// api_key?id=k1&owner=true with keys and _privileges with privs; a body ""
// answers 401. Any other path is 404.
func securityES(t *testing.T, auth, keys, privs string) *fakeES {
	t.Helper()
	answer := func(w http.ResponseWriter, body string) {
		if body == "" {
			esJSON(w, http.StatusUnauthorized, `{"status":401}`)
			return
		}
		esJSON(w, http.StatusOK, body)
	}
	return startES(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/_security/_authenticate":
			answer(w, auth)
		case "/_security/api_key?id=k1&owner=true":
			answer(w, keys)
		case "/_security/user/_privileges":
			answer(w, privs)
		default:
			esJSON(w, http.StatusNotFound, `{}`)
		}
	})
}

const (
	userAuth = `{"username":"agent","roles":["werbot_read"],"authentication_type":"realm"}`
	keyAuth  = `{"username":"owner","authentication_type":"api_key","api_key":{"id":"k1","name":"ro"}}`
)

func checkES(t *testing.T, f *fakeES, agent gateway.Secret) (status, detail string) {
	t.Helper()
	r := resourceOf(t, f.URL, func(c *elasticsearchv1.Config) { c.AgentUsername = "agent" })
	status, detail = Connector{}.CheckReadonly(t.Context(), r, passwordSecret("primary-unused"), agent, tcpDial)
	if strings.Contains(detail, marker) || strings.Contains(detail, keyMarker) {
		t.Fatal("a readonly detail carries the agent credential")
	}
	return status, detail
}

// A user's _privileges and an API key's role descriptors (or, without
// any, its owner's _privileges) pass only within the read allowlist; any
// other status of a _security call is error (Ruling C14).
func TestESReadonlyCheck(t *testing.T) {
	key := gateway.Secret{Kind: string(connector.CredentialAPIKey), Value: []byte(keyMarker)}
	user := passwordSecret(marker)
	readPrivs := `{"cluster":["monitor"],"global":[],"indices":[{"names":["logs-*"],"privileges":["read","view_index_metadata"],"allow_restricted_indices":false}],"applications":[{"application":"kibana","privileges":["all"],"resources":["*"]}],"run_as":[],"remote_indices":[{"clusters":["c1"],"names":["x"],"privileges":["read_cross_cluster"]}],"remote_cluster":[]}`
	cases := []struct {
		name              string
		secret            gateway.Secret
		auth, keys, privs string
		status, detail    string
	}{
		{"user read", user, userAuth, "", readPrivs, gateway.ReadonlyOK, ""},
		{"user write", user, userAuth, "", `{"cluster":[],"indices":[{"names":["logs-*","app"],"privileges":["read","write"]}]}`,
			gateway.ReadonlyHasWrite, "index privilege write on logs-*,app"},
		{"user manage", user, userAuth, "", `{"cluster":["monitor","manage"],"indices":[]}`, gateway.ReadonlyHasWrite, "cluster privilege manage"},
		{"user run_as", user, userAuth, "", `{"cluster":[],"indices":[],"run_as":["x"]}`, gateway.ReadonlyHasWrite, "run_as is not empty"},
		{"user global", user, userAuth, "", `{"global":[{"application":{"manage":{"applications":["*"]}}}]}`, gateway.ReadonlyHasWrite, "global privileges are not empty"},
		{"user remote_cluster", user, userAuth, "", `{"remote_cluster":[{"clusters":["c"],"privileges":["monitor_enrich"]}]}`, gateway.ReadonlyHasWrite, "remote_cluster is not empty"},
		{"user remote write", user, userAuth, "", `{"remote_indices":[{"clusters":["c"],"names":["r"],"privileges":["all"]}]}`, gateway.ReadonlyHasWrite, "index privilege all on r"},
		{"key descriptors read", key, keyAuth, `{"api_keys":[{"id":"k1","role_descriptors":{"ro":{"cluster":["monitor"],"indices":[{"names":["*"],"privileges":["read"]}],"global":{}}}}]}`, "",
			gateway.ReadonlyOK, ""},
		{"key descriptors write", key, keyAuth, `{"api_keys":[{"id":"k1","role_descriptors":{"b":{"indices":[{"names":["i"],"privileges":["index"]}]},"a":{"cluster":["all"]}}}]}`, "",
			gateway.ReadonlyHasWrite, "cluster privilege all; index privilege index on i"},
		{"key descriptor global", key, keyAuth, `{"api_keys":[{"id":"k1","role_descriptors":{"g":{"global":{"application":{"manage":{"applications":["*"]}}}}}}]}`, "",
			gateway.ReadonlyHasWrite, "global privileges are not empty"},
		{"key owner read", key, keyAuth, `{"api_keys":[{"id":"k1","role_descriptors":{}}]}`, readPrivs, gateway.ReadonlyOK, ""},
		{"key owner write", key, keyAuth, `{"api_keys":[{"id":"k1"}]}`, `{"cluster":["all"],"indices":[{"names":["*"],"privileges":["all"]}]}`,
			gateway.ReadonlyHasWrite, "cluster privilege all; index privilege all on *"},
		{"key not listed", key, keyAuth, `{"api_keys":[{"id":"k2"}]}`, readPrivs, gateway.ReadonlyError, "elasticsearch: api key not found"},
		{"key refused", key, keyAuth, "", readPrivs, gateway.ReadonlyError, "http 401"},
		{"authenticate refused", user, "", "", readPrivs, gateway.ReadonlyError, "http 401"},
		{"privileges refused", user, userAuth, "", "", gateway.ReadonlyError, "http 401"},
		{"privileges not json", user, userAuth, "", `[`, gateway.ReadonlyError, "elasticsearch: unrecognized /_security/user/_privileges reply"},
	}
	for _, c := range cases {
		f := securityES(t, c.auth, c.keys, c.privs)
		status, detail := checkES(t, f, c.secret)
		if status != c.status || detail != c.detail {
			t.Errorf("%s: got %s %q, want %s %q", c.name, status, detail, c.status, c.detail)
		}
		for _, req := range f.requests() {
			if req.Method != http.MethodGet || strings.Contains(req.URI, "limited_by") {
				t.Errorf("%s: request %s %s", c.name, req.Method, req.URI)
			}
		}
	}
}

// The check sends the agent's own Authorization: Basic of agent_username
// for a password, ApiKey for a key; a password without agent_username is
// error before any request.
func TestESReadonlyAuthorization(t *testing.T) {
	f := securityES(t, userAuth, "", `{}`)
	if status, _ := checkES(t, f, passwordSecret(marker)); status != gateway.ReadonlyOK {
		t.Fatalf("got %s", status)
	}
	user, pw, ok := (&http.Request{Header: f.requests()[0].Header}).BasicAuth()
	if !ok || user != "agent" || pw != marker {
		t.Fatal("the check did not log in as agent_username with the agent password")
	}
	f = securityES(t, keyAuth, `{"api_keys":[{"id":"k1"}]}`, `{}`)
	checkES(t, f, gateway.Secret{Kind: string(connector.CredentialAPIKey), Value: []byte(keyMarker)})
	if f.requests()[0].Header.Get("Authorization") != "ApiKey "+keyMarker {
		t.Fatal("the check did not send the agent's API key")
	}
	f = securityES(t, userAuth, "", `{}`)
	r := resourceOf(t, f.URL, nil)
	status, detail := Connector{}.CheckReadonly(t.Context(), r, gateway.Secret{}, passwordSecret(marker), tcpDial)
	if status != gateway.ReadonlyError || detail != "elasticsearch: agent_username is not set" || len(f.requests()) != 0 {
		t.Fatalf("no agent_username: got %s %q", status, detail)
	}
}

// A failed connection is a fixed error: no address, dial or TLS detail.
func TestESReadonlyConnectFails(t *testing.T) {
	r := resourceOf(t, "http://es.internal:9200", func(c *elasticsearchv1.Config) { c.AgentUsername = "agent" })
	refuse := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("dial tcp 10.9.8.7:9200: refused")
	}
	status, detail := Connector{}.CheckReadonly(t.Context(), r, gateway.Secret{}, passwordSecret(marker), refuse)
	if status != gateway.ReadonlyError || detail != "elasticsearch: connection failed" {
		t.Fatalf("got %s %q", status, detail)
	}
}
