package export

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// Kind limits: the defaults of a zero MaxBatch and MaxBatchBytes, and the
// bound of AuditSinkKind.Timeout (one Deliver within the audit.export job).
const (
	defaultMaxBatch      = 500
	defaultMaxBatchBytes = 1 << 20
	maxKindTimeout       = 5*time.Minute + 30*time.Second
)

var (
	kindName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	// sinkFormats are the format names a kind may accept.
	sinkFormats = []string{"ocsf", "native", "cef", "leef"}
)

// Registry holds the audit sink kinds: the core kinds and the kinds modules
// add in Init. It is written only during start-up and read by every run.
type Registry struct {
	mu    sync.RWMutex
	kinds map[string]sdk.AuditSinkKind
}

// NewRegistry returns a registry of kinds; it panics on a kind Add refuses.
func NewRegistry(kinds ...sdk.AuditSinkKind) *Registry {
	r := &Registry{kinds: map[string]sdk.AuditSinkKind{}}
	for _, k := range kinds {
		if err := r.Add(k); err != nil {
			panic(err.Error())
		}
	}
	return r
}

// Add checks k, sets its zero limits to the defaults (MaxBatch 500,
// MaxBatchBytes 1 MiB, Timeout 15 s) and adds it. The errors are the sdk
// texts Host.AddAuditSink panics with.
func (r *Registry) Add(k sdk.AuditSinkKind) error {
	if reason := invalidKind(k); reason != "" {
		return fmt.Errorf("sdk: invalid audit sink kind %q: %s", k.Kind, reason)
	}
	k.MaxBatch = cmp.Or(k.MaxBatch, defaultMaxBatch)
	k.MaxBatchBytes = cmp.Or(k.MaxBatchBytes, defaultMaxBatchBytes)
	k.Timeout = cmp.Or(k.Timeout, DeliveryTimeout)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.kinds[k.Kind]; ok {
		return fmt.Errorf("sdk: duplicate audit sink kind %q", k.Kind)
	}
	r.kinds[k.Kind] = k
	return nil
}

// invalidKind is why k cannot be added, or empty.
func invalidKind(k sdk.AuditSinkKind) string {
	for _, c := range []struct {
		bad    bool
		reason string
	}{
		{!kindName.MatchString(k.Kind), "kind must match " + kindName.String()},
		{len(k.Formats) == 0, "no formats"},
		{slices.ContainsFunc(k.Formats, func(f string) bool { return !slices.Contains(sinkFormats, f) }),
			"formats must be among " + strings.Join(sinkFormats, ", ")},
		{k.Validate == nil || k.Deliver == nil, "Validate and Deliver are required"},
		{k.Timeout < 0 || k.Timeout > maxKindTimeout, "timeout must be between 0 and " + maxKindTimeout.String()},
		{k.MaxBatch < 0 || k.MaxBatchBytes < 0 || k.MaxEventAge < 0, "limits must not be negative"},
	} {
		if c.bad {
			return c.reason
		}
	}
	return ""
}

// GrantFunc is what an organization may use of a feature: the license and its
// plan.
type GrantFunc func(ctx context.Context, orgID uuid.UUID, f sdk.Feature) sdk.Grant

// Grants asks grant what orgID may use of the features of the module kinds
// names; without names, of every kind. A core kind asks nothing, a nil grant
// grants nothing. Ask before a transaction opens: the source of plans may be
// slow.
func (r *Registry) Grants(ctx context.Context, orgID uuid.UUID, grant GrantFunc, names ...string) map[sdk.Feature]sdk.Grant {
	out := map[sdk.Feature]sdk.Grant{}
	if grant == nil {
		return out
	}
	for _, k := range r.List() {
		if k.Feature == "" || (len(names) > 0 && !slices.Contains(names, k.Kind)) {
			continue
		}
		out[k.Feature] = grant(ctx, orgID, k.Feature)
	}
	return out
}

// Lookup returns the kind named kind.
func (r *Registry) Lookup(kind string) (sdk.AuditSinkKind, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.kinds[kind]
	return k, ok
}

// List returns every kind sorted by Kind.
func (r *Registry) List() []sdk.AuditSinkKind {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.SortedFunc(maps.Values(r.kinds), func(a, b sdk.AuditSinkKind) int { return strings.Compare(a.Kind, b.Kind) })
}
