package p3stand

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
)

// webhookSink is the product's webhook sink to url, signed with secret.
func webhookSink(t *testing.T, url, secret string) export.Sink {
	t.Helper()
	s, err := export.Open(export.SinkConfig{Kind: "webhook", Config: export.Config{URL: url}, Secret: export.Secret{Current: secret}})
	require.NoError(t, err)
	return s
}

// records are OCSF-shaped records of ids, as the sink delivers them.
func records(ids ...uuid.UUID) []export.Record {
	out := make([]export.Record, len(ids))
	for i, id := range ids {
		out[i] = export.Record{ID: id, Body: []byte(`{"class_uid":6003,"metadata":{"uid":"` + id.String() + `"}}`)}
	}
	return out
}

// TestReceiverChecksSignature: a batch the product signs with the
// receiver's secret is recorded in order; a batch signed with another
// secret and an unsigned request are refused, counted and not recorded.
func TestReceiverChecksSignature(t *testing.T) {
	r := newReceiver(0)
	secret := export.NewWebhookSecret()
	r.SetSecret(secret)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()

	require.NoError(t, webhookSink(t, srv.URL+"/hook", secret).Deliver(ctx, records(a, b)))
	assert.Equal(t, []uuid.UUID{a, b}, r.UIDs())
	assert.Equal(t, []uuid.UUID{b}, r.UIDsFrom(1), "only the uids from the index on")
	assert.Empty(t, r.UIDsFrom(3), "an index past the end")
	assert.Zero(t, r.Rejected())

	err := webhookSink(t, srv.URL+"/hook", export.NewWebhookSecret()).Deliver(ctx, records(uuid.New()))
	require.ErrorContains(t, err, "status 401", "another secret")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/hook", strings.NewReader(string(records(uuid.New())[0].Body)))
	require.NoError(t, err)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "unsigned")

	assert.Equal(t, 2, r.Rejected())
	assert.Equal(t, []uuid.UUID{a, b}, r.UIDs(), "refused deliveries are not recorded")
}

// TestReceiverMaxInFlight: deliveries that overlap during the delay are
// counted at once.
func TestReceiverMaxInFlight(t *testing.T) {
	r := newReceiver(300 * time.Millisecond)
	secret := export.NewWebhookSecret()
	r.SetSecret(secret)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	sinks := []export.Sink{webhookSink(t, srv.URL+"/hook", secret), webhookSink(t, srv.URL+"/hook", secret)}
	var wg sync.WaitGroup
	for _, s := range sinks {
		wg.Go(func() { assert.NoError(t, s.Deliver(context.Background(), records(uuid.New()))) })
	}
	wg.Wait()
	assert.Equal(t, 2, r.MaxInFlight())
	assert.Len(t, r.UIDs(), 2)
}
