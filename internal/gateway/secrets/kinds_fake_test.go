package secrets

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// The described kinds of the resolver tests: batch (licensed, BatchFetcher),
// rot (Retryable) and plain (Fetch only).
var (
	batchKind = batchFake{newKindFake("batch", "batchfeature")}
	rotKind   = rotFake{newKindFake("rot", "")}
	plainKind = newKindFake("plain", "")
)

func init() {
	secrets.Register(batchKind)
	secrets.Register(rotKind)
	secrets.Register(plainKind)
}

// kindFake is a provider with Describer whose scheme is its kind. A value is
// values[path], else "v:" + path; errs[path] fails a path; block makes every
// call wait for its context; during runs inside Fetch with the Auth.
type kindFake struct {
	kind    string
	feature sdk.Feature

	mu        sync.Mutex
	values    map[string]string
	errs      map[string]error
	block     bool
	short     bool // FetchBatch answers one result less
	during    func(ctx context.Context, a secrets.Auth)
	fetches   []secrets.Ref
	batches   [][]secrets.Ref
	refetches []string // the rejected values
	pings     int
}

func newKindFake(kind string, feature sdk.Feature) *kindFake {
	return &kindFake{kind: kind, feature: feature}
}

func (k *kindFake) Kind() string         { return k.kind }
func (k *kindFake) Scheme() string       { return k.kind }
func (k *kindFake) Feature() sdk.Feature { return k.feature }

func (*kindFake) AuthMethods() map[string]secrets.Material {
	return map[string]secrets.Material{"oidc": secrets.MaterialJWT, "key": secrets.MaterialSecret,
		"sa": secrets.MaterialSAToken, "cert": secrets.MaterialCert}
}

func (*kindFake) ValidateStore(st secrets.Store) (secrets.Store, error) { return st, nil }
func (*kindFake) ValidateRef(secrets.Store, secrets.Ref) error          { return nil }

func (k *kindFake) Fetch(ctx context.Context, _ secrets.Store, ref secrets.Ref, a secrets.Auth) ([]byte, error) {
	k.mu.Lock()
	k.fetches = append(k.fetches, ref)
	during := k.during
	k.mu.Unlock()
	if during != nil {
		during(ctx, a)
	}
	return k.value(ctx, ref.Path)
}

// value answers path, or waits for ctx when blocked.
func (k *kindFake) value(ctx context.Context, path string) ([]byte, error) {
	k.mu.Lock()
	block, err, v := k.block, k.errs[path], k.values[path]
	k.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if v == "" {
		v = "v:" + path
	}
	return []byte(v), nil
}

// reset drops the recorded calls and the configured answers.
func (k *kindFake) reset() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.values, k.errs, k.block, k.short, k.during = map[string]string{}, map[string]error{}, false, false, nil
	k.fetches, k.batches, k.refetches, k.pings = nil, nil, nil, 0
}

func (k *kindFake) set(path, value string, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.values[path], k.errs[path] = value, err
}

func (k *kindFake) setBlock() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.block = true
}

func (k *kindFake) calls() (fetches []secrets.Ref, batches [][]secrets.Ref, refetches []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.fetches, k.batches, k.refetches
}

type batchFake struct{ *kindFake }

func (b batchFake) FetchBatch(ctx context.Context, _ secrets.Store, refs []secrets.Ref, _ secrets.Auth) []secrets.Result {
	b.mu.Lock()
	b.batches = append(b.batches, refs)
	b.mu.Unlock()
	out := make([]secrets.Result, len(refs))
	for i, ref := range refs {
		out[i].Value, out[i].Err = b.value(ctx, ref.Path)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.short {
		return out[:len(out)-1]
	}
	return out
}

// Ping counts the checks of the batch kind's stores.
func (b batchFake) Ping(context.Context, secrets.Store, secrets.Auth) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pings++
	return nil
}

type rotFake struct{ *kindFake }

func (r rotFake) Refetch(ctx context.Context, _ secrets.Store, ref secrets.Ref, _ secrets.Auth, hint secrets.RetryHint) ([]byte, error) {
	r.mu.Lock()
	r.refetches = append(r.refetches, string(hint.Rejected))
	r.mu.Unlock()
	return r.value(ctx, ref.Path)
}

// resetKinds resets every described fake.
func resetKinds() {
	for _, k := range []*kindFake{batchKind.kindFake, rotKind.kindFake, plainKind} {
		k.reset()
	}
}

// grants is a license of the batch feature.
func grants(g sdk.Grant) func(sdk.Feature) sdk.Grant {
	return func(f sdk.Feature) sdk.Grant {
		if f == "batchfeature" {
			return g
		}
		return sdk.Grant{}
	}
}

// kindResolver is a resolver with the batch feature licensed (Enforce) over
// stores, its metrics, control and log.
type kindResolver struct {
	*Resolver
	reg *metrics.Registry
	ctl *fakeControl
	log *strings.Builder
}

func newKindResolver(license func(sdk.Feature) sdk.Grant, stores ...*gatewayv1.SecretStore) kindResolver {
	resetKinds()
	k := kindResolver{reg: metrics.NewRegistry(), ctl: &fakeControl{}, log: &strings.Builder{}}
	k.Resolver = New(k.ctl, refuseDial, false, k.reg, license, slog.New(slog.NewTextHandler(&syncWriter{b: k.log}, nil)))
	k.Update(stores)
	return k
}

// syncWriter guards a log buffer written from several goroutines.
type syncWriter struct {
	mu sync.Mutex
	b  *strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

var errStore = errors.New("store-detail-marker")
