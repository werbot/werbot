package esconnector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// agentUser sets the resource's agent_username.
func agentUser(c *elasticsearchv1.Config) { c.AgentUsername = "ro" }

func agentHooks(maxBytes int64) gateway.SessionHooks {
	return gateway.SessionHooks{PDP: &connectortest.PDP{}, Limits: &gateway.AgentLimits{MaxResultBytes: maxBytes, MaxQueries: 100}}
}

// TestESAgentResultLimit: a reply whose Content-Length passes the agent's
// limit is the gateway's 403; a chunked one is cut at the limit.
func TestESAgentResultLimit(t *testing.T) {
	var size atomic.Int64
	size.Store(4096)
	es := startES(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		if r.URL.Path == "/fixed/_search" {
			w.Header().Set("Content-Length", strconv.FormatInt(size.Load(), 10))
			_, _ = w.Write(bytes.Repeat([]byte("a"), int(size.Load())))
			return
		}
		for range size.Load() / 512 {
			_, _ = w.Write(bytes.Repeat([]byte("b"), 512))
			w.(http.Flusher).Flush()
		}
	})
	g := serveGW(t, es, gwOpts{hooks: agentHooks(1024), cfg: agentUser})
	gatewayAnswer(t, g.do(t, "GET", "/fixed/_search", ""), 403, "werbot: result exceeds 1024 bytes")

	res, err := g.send(t, "GET", "/chunked/_search", "")
	require.NoError(t, err)
	got, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	require.Error(t, err, "the reply is cut")
	assert.LessOrEqual(t, len(got), 1024)
	lines := g.entries(t)
	require.Len(t, lines, 2)
	assert.Equal(t, "werbot: result exceeds 1024 bytes", lines[0].Error)
	assert.Equal(t, "werbot: result exceeds 1024 bytes", lines[1].Error)
	assert.LessOrEqual(t, lines[1].Bytes, int64(1024))

	size.Store(1024) // exactly the limit passes
	g = serveGW(t, es, gwOpts{hooks: agentHooks(1024), cfg: agentUser})
	r := g.do(t, "GET", "/chunked/_search", "")
	assert.Equal(t, http.StatusOK, r.Status)
	assert.Len(t, r.Body, 1024)
}

// TestESAgentApprovedWrite: an approved agent write runs with the write
// credential the approval releases for exactly ApprovalText; the agent's
// login never carries it, and the agent's next request is its own again
// (Ruling G2); the write is sent once, without idempotency keys (Ruling T9-c).
func TestESAgentApprovedWrite(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) { esJSON(w, http.StatusCreated, `{"result":"created"}`) })
	var gotID string
	var gotSHA [32]byte
	var calls atomic.Int32
	h := agentHooks(1 << 20)
	h.PDP, h.Approver = approveWrites(), &fakeApprover{status: "approved"}
	h.WriteCredential = func(_ context.Context, id string, sha [32]byte) (gateway.Secret, error) {
		calls.Add(1)
		gotID, gotSHA = id, sha
		return passwordSecret("primary-pw-9d2"), nil
	}
	g := serveGW(t, es, gwOpts{hooks: h, cfg: agentUser})
	require.Equal(t, http.StatusCreated, g.do(t, "PUT", "/logs/_doc/1", `{"a":1}`,
		"Idempotency-Key", "k1", "X-Idempotency-Key", "k2").Status)
	assert.EqualValues(t, 1, calls.Load(), "the write credential is released once")
	require.Equal(t, http.StatusCreated, g.do(t, "GET", "/logs/_doc/1", "").Status)
	reqs := es.requests()
	require.Len(t, reqs, 2)
	if reqs[0].Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("app:primary-pw-9d2")) {
		t.Fatal("the approved write did not run with the write credential")
	}
	if reqs[1].Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("ro:"+marker)) {
		t.Fatal("the agent's next request did not run with its own credential")
	}
	for _, name := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
		assert.Empty(t, reqs[0].Header.Values(name), "a key that lets the transport resend the write never reaches the database")
	}
	assert.Equal(t, "ap1", gotID)
	assert.Equal(t, sha256.Sum256([]byte("-- database: \nPUT /logs/_doc/1\n"+`{"a":1}`)), gotSHA)

	h.WriteCredential = func(context.Context, string, [32]byte) (gateway.Secret, error) {
		return gateway.Secret{}, errors.New("not approved")
	}
	g = serveGW(t, es, gwOpts{hooks: h, cfg: agentUser})
	gatewayAnswer(t, g.do(t, "PUT", "/logs/_doc/1", `{"a":1}`), 403, "werbot: query denied: write not approved")
	assert.Len(t, es.requests(), 2)
}

// TestESAgentMasking: an agent's reply passes h.Mask (owner O5) with its
// length fixed; compression is not asked of the database, an encoded
// reply is refused.
func TestESAgentMasking(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gz/_search" {
			w.Header().Set("Content-Encoding", "gzip")
		}
		esJSON(w, http.StatusOK, `{"token":"`+marker+`"}`)
	})
	h := agentHooks(1 << 20)
	h.Mask = func(p []byte) []byte { return bytes.ReplaceAll(p, []byte(marker), []byte("[masked]")) }
	g := serveGW(t, es, gwOpts{hooks: h, cfg: agentUser})
	r := g.do(t, "GET", "/logs/_search", "", "Accept-Encoding", "gzip")
	require.Equal(t, http.StatusOK, r.Status)
	if strings.Contains(r.Body, marker) {
		t.Fatal("the reply was not masked")
	}
	assert.Equal(t, `{"token":"[masked]"}`, r.Body)
	assert.Equal(t, strconv.Itoa(len(r.Body)), r.Header.Get("Content-Length"))
	assert.Empty(t, es.requests()[0].Header.Values("Accept-Encoding"))
	assert.Equal(t, http.StatusBadGateway, g.do(t, "GET", "/gz/_search", "").Status)
}

// TestESAgentMaskingOverLimit: a chunked reply past the limit is refused
// even when masking would shrink its first limit bytes below it: never a
// cut reply as a whole one, never a secret cut at the limit (Rulings O5, G8).
func TestESAgentMaskingOverLimit(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		_, _ = io.WriteString(w, strings.Repeat("a", 900)+marker) // masked: shorter by len(marker)-8
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, strings.Repeat("a", 1005-900-len(marker))+marker+strings.Repeat("b", 500)) // a secret across the cut
	})
	h := agentHooks(1024)
	h.Mask = func(p []byte) []byte { return bytes.ReplaceAll(p, []byte(marker), []byte("[masked]")) }
	g := serveGW(t, es, gwOpts{hooks: h, cfg: agentUser})
	r := g.do(t, "GET", "/logs/_search", "")
	if strings.Contains(r.Body, "es-secret") { // the part of the second secret before the cut
		t.Fatal("a part of the secret reached the agent")
	}
	gatewayAnswer(t, r, 403, "werbot: result exceeds 1024 bytes")
}

// TestESAgentAsksIdentity: a bounded session without masking asks for no
// compression, so max_result_bytes bounds the decoded reply (Ruling G8).
func TestESAgentAsksIdentity(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{hooks: agentHooks(1 << 20), cfg: agentUser})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/logs/_search", "", "Accept-Encoding", "gzip").Status)
	assert.Empty(t, es.requests()[0].Header.Values("Accept-Encoding"))

	g = serveGW(t, es, gwOpts{})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/logs/_search", "", "Accept-Encoding", "gzip").Status)
	assert.Equal(t, "gzip", es.requests()[1].Header.Get("Accept-Encoding"), "a person without a bound keeps it")
}
