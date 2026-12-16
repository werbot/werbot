package secrets

import (
	"bytes"
	"context"

	"github.com/werbot/werbot/sdk/secrets"
)

// Refetch reads ref again after the target refused rejected, within
// RefetchTimeout: a pinned reference returns rejected without a call, for
// every provider (a fixed version cannot rotate); otherwise a Retryable
// provider gets rejected as the hint and any other is fetched again.
// The value passes the checks of Resolve (check nil: none); errors are
// those of Resolve. Fetch has Refetch set. The result is counted as new,
// same (equal to rejected) or error. rejected is a secret: never log it.
func (r *Resolver) Refetch(ctx context.Context, ref string, rejected []byte, check func([]byte) error) ([]byte, Fetch, error) {
	t, err := r.target(ref)
	t.f.Refetch = true
	var v []byte
	if err == nil {
		v, err = r.refetch(ctx, t, rejected)
	}
	if err == nil {
		err = accept(v, check)
	}
	if err != nil {
		r.refetched["error"].Inc()
		t.f.Error = refusal(err)
		return nil, t.f, sanitize(err)
	}
	if bytes.Equal(v, rejected) {
		r.refetched["same"].Inc()
	} else {
		r.refetched["new"].Inc()
	}
	return v, t.f, nil
}

func (r *Resolver) refetch(ctx context.Context, t target, rejected []byte) ([]byte, error) {
	if t.ref.Pinned() {
		return bytes.Clone(rejected), nil
	}
	defer r.settle(t.st)
	ctx, cancel := context.WithTimeout(ctx, secrets.RefetchTimeout)
	defer cancel()
	if rp, ok := t.p.(secrets.Retryable); ok {
		return rp.Refetch(ctx, t.st, t.ref, r.auth, secrets.RetryHint{Rejected: rejected})
	}
	return t.p.Fetch(ctx, t.st, t.ref, r.auth)
}
