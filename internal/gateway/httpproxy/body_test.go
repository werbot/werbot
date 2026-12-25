package httpproxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

const actions = "/v2/droplets/1/actions" // of the digitalocean body rule

// The body a rule needs is read, classified and sent on byte for byte.
func TestBodyRuleBuffered(t *testing.T) {
	var got string
	u := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
	})
	pdp := &policy{rule: allowAll}
	p, rec := l3Proxy(t, u, "digitalocean", pdp, gateway.SessionHooks{}, Config{})
	class := func() string { r := pdp.decided(); return strings.Join(r[len(r)-1].Classes, ",") }

	const body = "{ \"type\" : \"rebuild\",\n \"n\": 1.50 }\n"
	require.Equal(t, http.StatusOK, do(p, post(actions, "application/json", body)).Code)
	assert.Equal(t, "destructive", class())
	assert.Equal(t, body, got)
	require.Equal(t, http.StatusOK, do(p, post(actions, "application/json", `{"type":"snapshot"}`)).Code)
	assert.Equal(t, "write", class())
	require.Equal(t, http.StatusOK, do(p, post(actions, "application/json", "nope")).Code)
	assert.Equal(t, "opaque", class())
	assert.Equal(t, "nope", got)
	n := u.calls()

	for name, length := range map[string]int64{"declared": MaxPolicyBody + 1, "unknown": -1} {
		r := post(actions, "application/json", strings.Repeat("x", MaxPolicyBody+1))
		r.ContentLength = length
		b := refusalOf(t, do(p, r), http.StatusRequestEntityTooLarge)
		assert.Equal(t, "werbot: request body too large for policy check (1 MiB)", b.Error, name)
	}
	broken := post(actions, "application/json", "")
	broken.Body, broken.ContentLength = io.NopCloser(io.MultiReader(strings.NewReader(`{"type"`), failing{})), -1
	refusalOf(t, do(p, broken), http.StatusBadRequest)
	assert.Equal(t, n, u.calls(), "a body the policy cannot read never reaches the upstream")

	es := lines(t, p, rec)
	assert.Equal(t, "deny", es[len(es)-1].Decision)
	assert.Equal(t, int64(len(body)), es[0].ReqBytes)
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("the client left") }

// A body no rule asks for streams, however long.
func TestBodyNotReadWithoutRule(t *testing.T) {
	var n int64
	u := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) { n, _ = io.Copy(io.Discard, r.Body) })
	p, _ := l3Proxy(t, u, "digitalocean", &policy{rule: allowAll}, gateway.SessionHooks{}, Config{})
	require.Equal(t, http.StatusOK, do(p, post("/v2/volumes", "application/json", strings.Repeat("x", 5<<20))).Code)
	assert.Equal(t, int64(5<<20), n)
}

// The field is read only when every parser would read the same value.
func TestBodyFieldStrict(t *testing.T) {
	json := func(ct string) http.Header { return http.Header{"Content-Type": {ct}} }
	for name, h := range map[string]http.Header{
		"json": json("application/json"), "charset": json("application/json; charset=UTF-8"), "suffix": json("application/vnd.api+json"),
	} {
		v, ok := bodyField(h, []byte(`{"a":{"type":"x"},"type":"rebuild"}`), "type")
		assert.True(t, ok, name)
		assert.Equal(t, "rebuild", v, name)
	}
	const body = `{"type":"rebuild"}`
	encoded := json("application/json")
	encoded.Set("Content-Encoding", "gzip")
	for _, c := range []struct {
		name string
		h    http.Header
		body string
	}{
		{"content encoding", encoded, body},
		{"form type", json("application/x-www-form-urlencoded"), body},
		{"no type", http.Header{}, body},
		{"another charset", json("application/json; charset=utf-16"), body},
		{"repeated key", json("application/json"), `{"type":"snapshot","type":"rebuild"}`},
		{"key in another case", json("application/json"), `{"type":"snapshot","Type":"rebuild"}`},
		{"only a key in another case", json("application/json"), `{"Type":"rebuild"}`},
		{"no key", json("application/json"), `{"a":{"type":"rebuild"}}`},
		{"not a string", json("application/json"), `{"type":["rebuild"]}`},
		{"null", json("application/json"), `{"type":null}`},
		{"not an object", json("application/json"), `["type","rebuild"]`},
		{"a second value", json("application/json"), body + body},
		{"cut", json("application/json"), `{"type":"rebuild"`},
		{"not UTF-8", json("application/json"), "{\"type\":\"rebuild\xff\"}"},
		{"empty", json("application/json"), ""},
	} {
		v, ok := bodyField(c.h, []byte(c.body), "type")
		assert.False(t, ok, c.name)
		assert.Empty(t, v, c.name)
	}
}

// Nothing the client sends after a body that was read goes out: the
// upstream sees its length and no trailers.
func TestReadBodyDropsTrailers(t *testing.T) {
	u := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) })
	p, _ := l3Proxy(t, u, "digitalocean", &policy{rule: allowAll}, gateway.SessionHooks{}, Config{})
	front := httptest.NewServer(p)
	t.Cleanup(front.Close)
	status, _ := send(t, front, "POST "+actions+" HTTP/1.1\r\nHost: app.example.test\r\nContent-Type: application/json\r\n"+
		"Transfer-Encoding: chunked\r\nTrailer: X-Extra\r\n\r\n12\r\n{\"type\":\"rebuild\"}\r\n0\r\nX-Extra: late\r\n\r\n")
	require.Equal(t, http.StatusOK, status)
	got := u.last(t)
	assert.Equal(t, int64(18), got.ContentLength)
	assert.Empty(t, got.TransferEncoding)
	assert.Empty(t, got.Trailer)

	r := post(actions, "application/json", `{"type":"rebuild"}`)
	r.Header.Set("Expect", "100-continue")
	require.Equal(t, http.StatusOK, do(p, r).Code)
	assert.Empty(t, u.last(t).Header.Values("Expect"), "the client has had its 100 Continue")
}
