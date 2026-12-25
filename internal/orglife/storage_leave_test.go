package orglife

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// leaving lets the caller go while the bucket works on method, or once the whole
// answer is there. A put that breaks off still stores its object, since the
// bucket may have all of it; a deletion that breaks off deletes nothing.
type leaving struct {
	next     http.RoundTripper
	method   string
	answered bool
	leave    context.CancelFunc
}

func (l leaving) RoundTrip(q *http.Request) (*http.Response, error) {
	if q.Method != l.method {
		return l.next.RoundTrip(q)
	}
	if !l.answered {
		l.leave()
	}
	broken := q.Context().Err()
	if broken != nil && q.Method != http.MethodPut {
		return nil, broken
	}
	res, err := l.next.RoundTrip(q.WithContext(context.WithoutCancel(q.Context())))
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if broken != nil || err != nil {
		return nil, errors.Join(broken, err)
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	l.leave()
	return res, nil
}

// TestSetStorageCallerLeaves: a caller that leaves learns nothing about the
// bucket and changes nothing, and no object of the check stays there.
func TestSetStorageCallerLeaves(t *testing.T) {
	r := newStoresRig(t)
	r.set(t, r.b, r.fake.settings())
	ofB, eventsB := r.row(t, r.b.ID), r.events(t, r.b.ID)
	r.set(t, r.a, r.fake.settings())
	row, events := r.row(t, r.a.ID), r.events(t, r.a.ID)
	all := []string{"PUT", "GET", "POST"}
	for name, tt := range map[string]struct {
		method   string
		answered bool // the caller leaves with the answer there, not before it
		requests []string
	}{
		"during put":    {http.MethodPut, false, []string{"PUT", "POST"}},
		"after put":     {http.MethodPut, true, []string{"PUT", "POST"}},
		"during get":    {http.MethodGet, false, all},
		"after get":     {http.MethodGet, true, all},
		"during delete": {http.MethodPost, false, all},
	} {
		ctx, cancel := context.WithCancel(owner(t, r.a))
		next := newOwnFake(t)
		r.stores.ownHTTP = &http.Client{Transport: leaving{r.fake.client.Transport, tt.method, tt.answered, cancel}}
		_, err := r.storage.Set(ctx, next.settings(), testSecret)
		assert.ErrorIs(t, err, context.Canceled, name)
		assert.Equal(t, tt.requests, next.methods(), name)
		assert.Zero(t, next.Count(""), name)
	}

	ctx, cancel := context.WithCancel(owner(t, r.a))
	next := newOwnFake(t)
	r.stores.ownHTTP = r.fake.client
	r.allow = func(context.Context, uuid.UUID) error {
		cancel()
		return nil
	}
	_, err := r.storage.Set(ctx, next.settings(), testSecret)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, next.lines(), "gone before the check: nothing is sent")

	assert.Equal(t, row, r.row(t, r.a.ID))
	assert.Equal(t, events, r.events(t, r.a.ID))
	assert.Equal(t, ofB, r.row(t, r.b.ID))
	assert.Equal(t, eventsB, r.events(t, r.b.ID))
}
