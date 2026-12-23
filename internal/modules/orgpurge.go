package modules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/tenancy"
)

// maxPurgeLeft bounds what one hook names as left, in bytes of JSON: it stays in the
// audit log of the installation for good.
const maxPurgeLeft = 64 << 10

// maxPurgeDepth bounds how deep it is nested, itself included: the report around it
// has to stay below the depth that encoding/json reads.
const maxPurgeDepth = 32

// errPurgeHookPanic stands for a purge hook's panic: the panic value may carry
// data of the organization, so it stays out of the error.
var errPurgeHookPanic = errors.New("panicked")

// purgeHook removes what a module keeps of an organization outside the core, and
// answers what it leaves.
type purgeHook = func(ctx context.Context, orgID uuid.UUID) (left map[string]any, err error)

// OnOrgPurge keeps fn for PurgeHooks.
func (m *module) OnOrgPurge(fn func(ctx context.Context, orgID uuid.UUID) (left map[string]any, err error)) {
	m.mustInit("OnOrgPurge")
	if fn == nil {
		panic("sdk: nil purge hook")
	}
	m.purges = append(m.purges, func(ctx context.Context, orgID uuid.UUID) (left map[string]any, err error) {
		defer func() {
			if recover() != nil {
				left, err = nil, errPurgeHookPanic
			}
		}()
		named, err := fn(tenancy.WithOrg(ctx, orgID), orgID)
		left, unfit := storable(named)
		if err == nil {
			err = unfit
		}
		return left, err
	})
}

// storable copies left as the report of a purge and the audit log store it (jsonb), so
// that a module cannot change it later. What they cannot store is an error of the
// module: found only when it is stored, it would stop the purge for good.
func storable(left map[string]any) (stored map[string]any, err error) {
	raw, err := json.Marshal(left)
	switch {
	case err != nil:
		return nil, err
	case len(raw) > maxPurgeLeft:
		return nil, fmt.Errorf("left has %d bytes as JSON, more than %d", len(raw), maxPurgeLeft)
	case bytes.Contains(bytes.ReplaceAll(raw, []byte(`\\`), nil), []byte(`\u0000`)):
		return nil, errors.New("left has a NUL character")
	}
	if err = json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	if deeper(stored, maxPurgeDepth) {
		return nil, fmt.Errorf("left is nested more than %d deep", maxPurgeDepth)
	}
	return stored, nil
}

// deeper reports whether v, as encoding/json reads it, has more than depth levels.
func deeper(v any, depth int) bool {
	next := func(v any) bool { return deeper(v, depth-1) }
	switch v := v.(type) {
	case map[string]any:
		return depth == 0 || slices.ContainsFunc(slices.Collect(maps.Values(v)), next)
	case []any:
		return depth == 0 || slices.ContainsFunc(v, next)
	}
	return false
}

// PurgeHooks are the hooks of OnOrgPurge with the Name of their module, in its
// order, whatever the grant of the module. A nil Host (a server without the module
// host) has none.
func (h *Host) PurgeHooks() iter.Seq2[string, purgeHook] {
	return func(yield func(string, purgeHook) bool) {
		if h == nil {
			return
		}
		for _, m := range h.mods {
			for _, hook := range m.purges {
				if !yield(m.m.Name, hook) {
					return
				}
			}
		}
	}
}
