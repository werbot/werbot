package export

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/sdktest/testca"
)

// recs returns n records with JSON bodies {"n":1}, {"n":2}, …
func recs(n int) []Record {
	out := make([]Record, n)
	for i := range out {
		out[i] = Record{ID: uuid.New(), Time: time.Now(), Class: fmt.Sprintf("e%d", i+1), Severity: 1,
			Body: fmt.Appendf(nil, `{"n":%d}`, i+1)}
	}
	return out
}

// captured is one request a test receiver saw.
type captured struct {
	header http.Header
	body   []byte
	path   string
}

// receiver returns a loopback HTTP server that answers status and sends
// every request it gets to the returned channel.
func receiver(t *testing.T, status int, extra http.Header) (*httptest.Server, <-chan captured) {
	t.Helper()
	ch := make(chan captured, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		select {
		case ch <- captured{header: r.Header.Clone(), body: body, path: r.URL.Path}:
		default: // a followed redirect loop must not block the handler
		}
		for k, v := range extra {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte("response body with s3cr3t detail"))
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

// verifySig checks one "v1,<base64>" signature independently of sign.
func verifySig(t *testing.T, secret, id, ts string, body []byte, sig string) bool {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	return sig == "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func openWebhookTo(t *testing.T, url string, secret Secret) Sink {
	t.Helper()
	s, err := Open(SinkConfig{Kind: "webhook", Config: Config{URL: url}, Secret: secret})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWebhookSignatureVector(t *testing.T) {
	key, err := webhookKey("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatal(err)
	}
	if got := sign(key, "msg_p5jXN8AQM9LWM0D4loKWxJek", 1614265330, []byte(`{"test": 2432232314}`)); got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Fatalf("sign = %q", got)
	}
	for _, bad := range []string{
		"whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 16)),
		"whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 65)),
		base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"whsec_not*base64",
	} {
		_, err := webhookKey(bad)
		if err == nil {
			t.Fatalf("webhookKey(%q) accepted a bad secret", bad)
		}
		if strings.Contains(err.Error(), bad) {
			t.Fatal("webhookKey error holds the secret")
		}
	}
	s := NewWebhookSecret()
	key, err = base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "whsec_"))
	if !strings.HasPrefix(s, "whsec_") || err != nil || len(key) != 32 || s == NewWebhookSecret() {
		t.Fatalf("NewWebhookSecret = %q", s)
	}
}

func TestWebhookDeliver(t *testing.T) {
	srv, got := receiver(t, http.StatusOK, nil)
	secret := NewWebhookSecret()
	batch := recs(3)
	if err := openWebhookTo(t, srv.URL+"/hook", Secret{Current: secret}).Deliver(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	c := <-got
	wantBody := `[{"n":1},{"n":2},{"n":3}]`
	if string(c.body) != wantBody || c.path != "/hook" {
		t.Fatalf("body %s path %s", c.body, c.path)
	}
	sum := sha256.Sum256(c.body)
	wantID := fmt.Sprintf("%s_%s_%x", batch[0].ID, batch[2].ID, sum[:8])
	if id := c.header.Get("webhook-id"); id != wantID {
		t.Fatalf("webhook-id = %q, want %q", id, wantID)
	}
	if c.header.Get("content-type") != "application/json" || c.header.Get("user-agent") != "werbot-audit-export" {
		t.Fatalf("headers %v", c.header)
	}
	ts := c.header.Get("webhook-timestamp")
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(unix, 0)).Abs() > 5*time.Second {
		t.Fatalf("webhook-timestamp = %q", ts)
	}
	if !verifySig(t, secret, wantID, ts, c.body, c.header.Get("webhook-signature")) {
		t.Fatalf("signature %q does not verify", c.header.Get("webhook-signature"))
	}
}

func TestWebhookStatuses(t *testing.T) {
	retryAfter := func(d time.Duration) func(error) bool {
		return func(err error) bool { ra, ok := errors.AsType[*RetryAfterError](err); return ok && ra.After == d }
	}
	for _, tc := range []struct {
		status int
		header http.Header
		want   string
		is     func(error) bool
	}{
		{http.StatusNoContent, nil, "", nil},
		{http.StatusInternalServerError, nil, "webhook: status 500", nil},
		{http.StatusGone, nil, "sink gone: 410", func(err error) bool { return errors.Is(err, ErrGone) }},
		{http.StatusTooManyRequests, http.Header{"Retry-After": {"120"}}, "sink asked to retry after 2m0s", retryAfter(120 * time.Second)},
		{http.StatusServiceUnavailable, http.Header{"Retry-After": {"7"}}, "sink asked to retry after 7s", retryAfter(7 * time.Second)},
		{http.StatusServiceUnavailable, nil, "webhook: status 503", nil},
		{http.StatusFound, http.Header{"Location": {"/elsewhere"}}, "webhook: status 302", nil},
	} {
		srv, got := receiver(t, tc.status, tc.header)
		err := openWebhookTo(t, srv.URL+"/hook", Secret{Current: NewWebhookSecret()}).Deliver(t.Context(), recs(1))
		if fmt.Sprint(err) != cmp.Or(tc.want, "<nil>") || (tc.is != nil && !tc.is(err)) {
			t.Fatalf("status %d: err = %v, want %q", tc.status, err, tc.want)
		}
		if c := <-got; c.path != "/hook" || len(got) != 0 {
			t.Fatalf("status %d: redirect followed", tc.status)
		}
	}
}

// TestWebhookTimeout: a batch delivery gives up on a silent receiver after
// DeliveryTimeout.
func TestWebhookTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openWebhookTo(t, "http://127.0.0.1:1/", Secret{Current: NewWebhookSecret()})
		s.(*webhook).client.Transport.(*http.Transport).DialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
			c, srv := net.Pipe()
			go func() { _, _ = io.Copy(io.Discard, srv); _ = srv.Close() }() // never answers
			return c, nil
		}
		start := time.Now()
		if err := (batchOut{sink: s, kind: sdk.AuditSinkKind{Timeout: DeliveryTimeout}, records: recs(1)}).deliver(t.Context()); err == nil {
			t.Fatal("Deliver to a silent receiver returned nil")
		}
		if d := time.Since(start); d != 15*time.Second {
			t.Fatalf("Deliver gave up after %s, want 15s", d)
		}
	})
}

func TestWebhookRotation(t *testing.T) {
	cur, prev := NewWebhookSecret(), NewWebhookSecret()
	for _, tc := range []struct {
		until time.Time
		n     int
	}{{time.Now().Add(time.Hour), 2}, {time.Now().Add(-time.Second), 1}} {
		srv, got := receiver(t, http.StatusOK, nil)
		s := openWebhookTo(t, srv.URL, Secret{Current: cur, Previous: prev, PreviousUntil: tc.until})
		if err := s.Deliver(t.Context(), recs(2)); err != nil {
			t.Fatal(err)
		}
		c := <-got
		sigs := strings.Split(c.header.Get("webhook-signature"), " ")
		id, ts := c.header.Get("webhook-id"), c.header.Get("webhook-timestamp")
		if len(sigs) != tc.n || !verifySig(t, cur, id, ts, c.body, sigs[0]) || (tc.n == 2 && !verifySig(t, prev, id, ts, c.body, sigs[1])) {
			t.Fatalf("PreviousUntil %s: signatures %q", tc.until, sigs)
		}
	}
}

func TestWebhookCAPEM(t *testing.T) {
	ca := testca.New(t)
	leaf, _ := ca.Issue(t, x509.ExtKeyUsageServerAuth)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	srv.StartTLS()
	defer srv.Close()
	for _, tc := range []struct {
		caPEM string
		ok    bool
	}{{ca.PEM, true}, {testca.New(t).PEM, false}, {"", false}} {
		s, err := Open(SinkConfig{Kind: "webhook", Config: Config{URL: srv.URL, CAPEM: tc.caPEM}, Secret: Secret{Current: NewWebhookSecret()}})
		if err != nil {
			t.Fatal(err)
		}
		err = s.Deliver(t.Context(), recs(1))
		_, x509Err := errors.AsType[*tls.CertificateVerificationError](err)
		if tc.ok != (err == nil) || (!tc.ok && !x509Err) {
			t.Fatalf("ca_pem pinned=%v: err = %v", tc.ok, err)
		}
	}
}

func TestSinkErrorHidesURL(t *testing.T) {
	err := openWebhookTo(t, "https://169.254.169.254/hook?token=s3cr3t", Secret{Current: NewWebhookSecret()}).Deliver(t.Context(), recs(1))
	if err == nil {
		t.Fatal("Deliver to a refused address returned nil")
	}
	if strings.Contains(err.Error(), "s3cr3t") {
		t.Fatal("delivery error holds the url")
	}
}
