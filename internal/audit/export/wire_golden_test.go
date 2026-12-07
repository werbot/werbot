package export_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
)

var update = flag.Bool("update", false, "rewrite testdata/wire")

// TestCoreSinksWireGolden pins what the phase-3 core sinks put on the wire
// for six fixed events: a later change of how sinks are opened or
// delivered must keep these bytes (P3 parity).
func TestCoreSinksWireGolden(t *testing.T) {
	p := newTLSPair(t)
	for _, c := range []struct {
		kind, format string
		pair         *tlsPair // nil: plain TCP (syslog cef)
		wire         func(*testing.T, *tlsPair, []export.Record) []byte
	}{
		{"webhook", "ocsf", &p, webhookWire},
		{"webhook", "native", &p, webhookWire},
		{"syslog", "ocsf", &p, syslogWire},
		{"syslog", "cef", nil, syslogWire},
		{"otlp", "ocsf", &p, otlpWire},
	} {
		t.Run(c.kind+"-"+c.format, func(t *testing.T) { golden(t, c.kind+"-"+c.format, c.wire(t, c.pair, wireRecords(t, c.format))) })
	}
}

// deliverCore is the only place of this test that knows how a core kind is
// opened and delivered; config and secret go through their stored JSON.
func deliverCore(t *testing.T, kind string, config, secret map[string]any, recs []export.Record) error {
	t.Helper()
	cfg := export.SinkConfig{Kind: kind}
	c, _ := json.Marshal(config) // strings, bools and times always encode
	s, _ := json.Marshal(secret)
	require.NoError(t, json.Unmarshal(c, &cfg.Config))
	require.NoError(t, json.Unmarshal(s, &cfg.Secret))
	sink, err := export.Open(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(t.Context(), export.DeliveryTimeout)
	defer cancel()
	return sink.Deliver(ctx, recs)
}

// wireEvents are six events with fixed ids and times: a login, an SSH session
// start, a refused command, an invite, a database query, an agent tool call.
func wireEvents() []export.Native {
	user := uuid.MustParse("01900000-0000-7000-8000-000000000001")
	sess := uuid.MustParse("01900000-0000-7000-8000-0000000000dd")
	event := func(i int, action string) export.Native {
		return export.Native{
			ID: uuid.MustParse(fmt.Sprintf("01900000-0000-7000-8000-0000000001%02d", i)), OrgID: uuid.MustParse("01900000-0000-7000-8000-0000000000bb"),
			Category: export.CategoryOf(export.StreamAudit, action), Action: action, Time: time.Date(2026, 12, 1, 10, 0, i, 123456000, time.UTC),
			Actor:  export.NativeActor{Kind: "user", UserID: &user, Login: "alice", Email: "alice@example.com"},
			Target: export.NativeTarget{Type: "resource", ID: "01900000-0000-7000-8000-0000000000ee", Name: "db1", ResourceType: "postgres"}, IP: "10.0.0.1",
		}
	}
	login := event(1, "auth.login")
	login.Target = export.NativeTarget{Type: "user", ID: user.String()}
	start := event(2, "session.start")
	start.Target = export.NativeTarget{Type: "session", ID: sess.String(), Name: "box", ResourceType: "ssh"}
	start.SessionID, start.SessionKind = &sess, "terminal"
	deny := event(3, "session.deny")
	deny.Data = map[string]any{"kind": "exec", "reason": "denied by policy"}
	invite := event(4, "member.invite")
	invite.Target, invite.Data = export.NativeTarget{}, map[string]any{"role": "member"}
	query := event(5, "query.query")
	query.Category, query.SessionID, query.SessionKind = export.CategoryOf(export.StreamQueries, "query"), &sess, "stream"
	query.Query = &export.NativeQuery{T: query.Time.Add(-time.Second), Kind: "query", Text: "SELECT 1", Classes: []string{"read"},
		Tables: []string{"users"}, Decision: "allow", Rows: 1, DurationUS: 1200, DBName: "app"}
	tool := event(6, "query.tool_call")
	tool.Category, tool.SessionID, tool.SessionKind = export.CategoryOf(export.StreamQueries, "tool_call"), &sess, "stream"
	tool.Actor.AgentRunID, tool.Actor.Agent = new(uuid.MustParse("01900000-0000-7000-8000-0000000000cc")), "claude"
	tool.Target = export.NativeTarget{Type: "resource", ID: "01900000-0000-7000-8000-0000000000ef", Name: "docs", ResourceType: "mcp"}
	tool.Query = &export.NativeQuery{T: tool.Time.Add(-time.Second), Kind: "tool_call", Text: "search", Classes: []string{"read"}, Decision: "allow"}
	return []export.Native{login, start, deny, invite, query, tool}
}

// wireRecords formats wireEvents in format, one chain through the batch as
// an export run moves it.
func wireRecords(t *testing.T, format string) []export.Record {
	t.Helper()
	f := audit.Formats("1.0.0")[format]
	chain := export.Chain{UID: "01900000-0000-7000-8000-00000000ffff"}
	var recs []export.Record
	for _, n := range wireEvents() {
		r, err := f(n, &chain)
		require.NoError(t, err)
		recs = append(recs, r)
	}
	return recs
}

// webhookWire delivers recs to a TLS receiver with a current and a
// previous signing secret; each signature is checked, then shown as <sig>.
func webhookWire(t *testing.T, p *tlsPair, recs []export.Record) []byte {
	keys := [][]byte{bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)}
	url, got := httpReceiver(t, p)
	config := map[string]any{"url": url + "/hook?team=sec", "ca_pem": p.certPEM}
	secret := map[string]any{"previous_until": time.Now().Add(time.Hour),
		"current": "whsec_" + base64.StdEncoding.EncodeToString(keys[0]), "previous": "whsec_" + base64.StdEncoding.EncodeToString(keys[1])}
	require.NoError(t, deliverCore(t, "webhook", config, secret, recs))
	r := <-got
	ts, err := strconv.ParseInt(r.header.Get("webhook-timestamp"), 10, 64)
	require.NoError(t, err)
	require.InDelta(t, time.Now().Unix(), ts, 60)
	sigs := strings.Split(r.header.Get("webhook-signature"), " ")
	require.Len(t, sigs, len(keys))
	for i, key := range keys {
		mac := hmac.New(sha256.New, key)
		fmt.Fprintf(mac, "%s.%d.%s", r.header.Get("webhook-id"), ts, r.body)
		require.Equal(t, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)), sigs[i], "signature %d", i)
		sigs[i] = "<sig>"
	}
	r.header.Set("webhook-timestamp", "<ts>")
	r.header.Set("webhook-signature", strings.Join(sigs, " "))
	return r.wire()
}

// otlpWire delivers recs to a TLS OTLP receiver; ObservedTimeUnixNano (the
// delivery time) is shown as 0, Content-Length stays the sent one.
func otlpWire(t *testing.T, p *tlsPair, recs []export.Record) []byte {
	url, got := httpReceiver(t, p)
	config := map[string]any{"url": url + "/otel", "ca_pem": p.certPEM}
	secret := map[string]any{"headers": map[string]string{"Authorization": "Bearer wire-golden", "X-Scope-OrgID": "werbot"}}
	require.NoError(t, deliverCore(t, "otlp", config, secret, recs))
	r := <-got
	var data logsv1.LogsData
	require.NoError(t, proto.Unmarshal(r.body, &data))
	for _, lr := range data.GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords() {
		require.NotZero(t, lr.GetObservedTimeUnixNano())
		lr.ObservedTimeUnixNano = 0
	}
	var err error
	r.body, err = proto.MarshalOptions{Deterministic: true}.Marshal(&data)
	require.NoError(t, err)
	return r.wire()
}

// syslogWire delivers recs to a loopback syslog receiver: over TLS that
// requires p's client certificate when p is set, else plain TCP. HOSTNAME
// is shown as <host>; every octet count is checked, then recomputed.
func syslogWire(t *testing.T, p *tlsPair, recs []export.Record) []byte {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	config, secret := map[string]any{"address": ln.Addr().String()}, map[string]any{}
	if p != nil {
		clients := x509.NewCertPool()
		clients.AddCert(p.cert.Leaf)
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{p.cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients})
		config["tls"], config["ca_pem"], secret["client_cert_pem"] = true, p.certPEM, p.certPEM+p.keyPEM
	}
	got := make(chan []byte, 1)
	go func() {
		var b []byte
		if c, err := ln.Accept(); err == nil {
			b, _ = io.ReadAll(c)
			_ = c.Close()
		}
		got <- b
	}()
	require.NoError(t, deliverCore(t, "syslog", config, secret, recs))
	return syslogFrames(t, <-got)
}

// syslogFrames rewrites octet-counted RFC 5424 frames with HOSTNAME <host>.
func syslogFrames(t *testing.T, raw []byte) []byte {
	t.Helper()
	var out []byte
	for len(raw) > 0 {
		head, rest, ok := bytes.Cut(raw, []byte{' '})
		require.True(t, ok, "frame without octet count")
		n, err := strconv.Atoi(string(head))
		require.NoError(t, err)
		require.LessOrEqual(t, n, len(rest), "octet count past the stream")
		fields := strings.SplitN(string(rest[:n]), " ", 4) // PRI+VERSION, TIMESTAMP, HOSTNAME, rest
		require.Len(t, fields, 4)
		fields[2] = "<host>"
		msg := strings.Join(fields, " ")
		out = append(append(strconv.AppendInt(out, int64(len(msg)), 10), ' '), msg...)
		raw = rest[n:]
	}
	return out
}

// httpRequest is what an HTTP receiver got.
type httpRequest struct {
	method, target string
	header         http.Header
	body           []byte
}

// wire is "<method> <target>", the headers sorted one per line, a blank
// line and the body.
func (r httpRequest) wire() []byte {
	out := []byte(r.method + " " + r.target + "\n")
	for _, k := range slices.Sorted(maps.Keys(r.header)) {
		out = fmt.Appendf(out, "%s: %s\n", k, strings.Join(r.header[k], ", "))
	}
	return append(append(out, '\n'), r.body...)
}

// httpReceiver is a TLS server with p's certificate that answers 200 and
// passes on the one request it expects; a further request fails the test.
func httpReceiver(t *testing.T, p *tlsPair) (string, <-chan httpRequest) {
	got := make(chan httpRequest, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		select {
		case got <- httpRequest{method: r.Method, target: r.RequestURI, header: r.Header.Clone(), body: body}:
		default:
			t.Error("receiver got more than one request")
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{p.cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL, got
}

// golden compares got with testdata/wire/<name>.golden byte for byte;
// -update rewrites the file.
func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "wire", name+".golden")
	if *update {
		require.NoError(t, os.WriteFile(path, got, 0o600))
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // fixed test path
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
}

// tlsPair is one self-signed certificate for 127.0.0.1 that serves as
// server certificate, client certificate and the only root.
type tlsPair struct {
	cert            tls.Certificate
	certPEM, keyPEM string
}

func newTLSPair(t *testing.T) tlsPair {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "werbot wire golden"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, _ := x509.MarshalECPrivateKey(key) // never fails for a P-256 key
	p := tlsPair{
		certPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		keyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})),
	}
	p.cert, err = tls.X509KeyPair([]byte(p.certPEM), []byte(p.keyPEM))
	require.NoError(t, err)
	return p
}
