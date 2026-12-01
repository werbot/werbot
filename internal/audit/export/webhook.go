package export

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// webhook posts a batch as a JSON array signed per Standard Webhooks.
type webhook struct {
	url       string
	client    *http.Client
	key, prev []byte // signing keys; prev only while now < prevUntil
	prevUntil time.Time
}

func openWebhook(c Config, s Secret) (Sink, error) {
	u, err := httpURL(c.URL)
	if err != nil {
		return nil, err
	}
	w := &webhook{url: u.String(), prevUntil: s.PreviousUntil}
	if w.key, err = webhookKey(s.Current); err != nil {
		return nil, err
	}
	if s.Previous != "" {
		if w.prev, err = webhookKey(s.Previous); err != nil {
			return nil, err
		}
	}
	tc, err := tlsConfig(c.CAPEM)
	if err != nil {
		return nil, err
	}
	w.client = newHTTPClient(tc)
	return w, nil
}

// Deliver posts the batch; webhook-id is "<first id>_<last id>_<first 16
// hex of sha256(body)>", so a retry of the same body keeps its id and a
// different body never reuses one.
func (w *webhook) Deliver(ctx context.Context, batch []Record) error {
	if len(batch) == 0 {
		return nil
	}
	body := []byte{'['}
	for i, r := range batch {
		if i > 0 {
			body = append(body, ',')
		}
		body = append(body, r.Body...)
	}
	body = append(body, ']')
	sum := sha256.Sum256(body)
	id := fmt.Sprintf("%s_%s_%x", batch[0].ID, batch[len(batch)-1].ID, sum[:8])
	now := time.Now()
	sig := sign(w.key, id, now.Unix(), body)
	if w.prev != nil && now.Before(w.prevUntil) {
		sig += " " + sign(w.prev, id, now.Unix(), body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("webhook: %w", err)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("user-agent", "werbot-audit-export")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
	req.Header.Set("webhook-signature", sig)
	return send(w.client, req, "webhook")
}

// SignWebhook returns the Standard Webhooks signature "v1,<base64 of
// HMAC-SHA256(key, id.ts.body)>" for secret "whsec_<base64 of 24–64 bytes>".
func SignWebhook(secret, id string, ts int64, body []byte) (string, error) {
	key, err := webhookKey(secret)
	if err != nil {
		return "", err
	}
	return sign(key, id, ts, body), nil
}

// NewWebhookSecret returns a new "whsec_" secret of 32 random bytes.
func NewWebhookSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never returns an error
	return "whsec_" + base64.StdEncoding.EncodeToString(b)
}

func webhookKey(secret string) ([]byte, error) {
	enc, ok := strings.CutPrefix(secret, "whsec_")
	key, err := base64.StdEncoding.DecodeString(enc)
	if !ok || err != nil || len(key) < 24 || len(key) > 64 {
		return nil, ErrSecret
	}
	return key, nil
}

func sign(key []byte, id string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%d.", id, ts)
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
