package p3stand

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// maxHookBody bounds a delivery the receiver reads: a batch is at most
// 1 MiB of events plus the array.
const maxHookBody = 4 << 20

// Receiver is a Standard Webhooks receiver of audit sink deliveries in the
// test process. It records the metadata.uid of every event of a correctly
// signed batch on arrival, then answers 204 after its delay; a request
// without a valid webhook-signature is refused with 401, counted and not
// recorded.
type Receiver struct {
	URL   string // https://host.docker.internal:<port>/hook
	CAPEM string // the stand CA: a sink's ca_pem

	delay time.Duration

	mu                    sync.Mutex
	key                   []byte // nil: every request is refused
	uids                  []uuid.UUID
	rejected              int
	inFlight, maxInFlight int
}

func newReceiver(delay time.Duration) *Receiver { return &Receiver{delay: delay} }

// StartReceiver serves a Receiver over TLS with the FakeHost certificate of
// dir where only this host and its containers reach it, so the stand's
// servers reach it at its URL and trust it with its CAPEM (preflight 26:
// C21). It answers each delivery after delay; Cleanup stops it.
func StartReceiver(t testing.TB, dir string, delay time.Duration) *Receiver {
	t.Helper()
	ln, base, ca, err := listenTLS(dir)
	if err != nil {
		t.Fatalf("receiver listener: %v", err)
	}
	r := newReceiver(delay)
	r.URL, r.CAPEM = base+"/hook", ca
	srv := &http.Server{Handler: r, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() }) // also ends the deliveries waiting out the delay
	return r
}

// SetSecret sets the sink's webhook secret ("whsec_<base64>") the
// signatures are checked with; a secret that does not decode refuses every
// request.
func (r *Receiver) SetSecret(whsec string) {
	enc, _ := strings.CutPrefix(whsec, "whsec_")
	key, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(key) == 0 {
		key = nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.key = key
}

// UIDs are the metadata.uid of the recorded events in arrival order, with repeats.
func (r *Receiver) UIDs() []uuid.UUID { return r.UIDsFrom(0) }

// UIDsFrom are UIDs from index i on, copied without the earlier ones: a
// poller of many deliveries reads only what arrived since its last look.
func (r *Receiver) UIDsFrom(i int) []uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]uuid.UUID(nil), r.uids[min(i, len(r.uids)):]...)
}

// Rejected is the number of requests refused for their signature.
func (r *Receiver) Rejected() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rejected
}

// MaxInFlight is the most requests the receiver served at once.
func (r *Receiver) MaxInFlight() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxInFlight
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	defer r.enter()()
	body, err := io.ReadAll(io.LimitReader(req.Body, maxHookBody))
	if err != nil {
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	if !r.signed(req.Header, body) {
		r.mu.Lock()
		r.rejected++
		r.mu.Unlock()
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	var batch []struct {
		Metadata struct {
			UID uuid.UUID `json:"uid"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &batch); err != nil {
		http.Error(w, "not a batch of events", http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	for _, e := range batch {
		r.uids = append(r.uids, e.Metadata.UID)
	}
	r.mu.Unlock()
	select {
	case <-time.After(r.delay):
	case <-req.Context().Done():
	}
	w.WriteHeader(http.StatusNoContent)
}

// enter counts a request in flight; the returned func counts it out.
func (r *Receiver) enter() func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inFlight++
	r.maxInFlight = max(r.maxInFlight, r.inFlight)
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.inFlight--
	}
}

// signed reports whether one of the "v1,<base64>" signatures of
// webhook-signature is HMAC-SHA256 of "<webhook-id>.<webhook-timestamp>.<body>"
// with the secret's key.
func (r *Receiver) signed(h http.Header, body []byte) bool {
	r.mu.Lock()
	key := r.key
	r.mu.Unlock()
	if key == nil {
		return false
	}
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s.%s.", h.Get("webhook-id"), h.Get("webhook-timestamp"))
	mac.Write(body)
	want := []byte("v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	for sig := range strings.FieldsSeq(h.Get("webhook-signature")) {
		if hmac.Equal([]byte(sig), want) {
			return true
		}
	}
	return false
}
