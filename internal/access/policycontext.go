package access

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// contextName is the form of a policy context provider name.
var contextName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// policyContext is a registered provider, its gate and what counts its
// failures.
type policyContext struct {
	pc     sdk.PolicyContext
	active gate
	failed func()
}

// AddPolicyContext registers pc after the providers already registered;
// failed counts its errors, panics and timeouts. It panics on an invalid
// name and a name already registered.
func (s *Service) AddPolicyContext(pc sdk.PolicyContext, active func(ctx context.Context, orgID uuid.UUID) bool, failed func()) {
	name := pc.Name()
	if !contextName.MatchString(name) {
		panic(fmt.Sprintf("sdk: invalid policy context name %q", name))
	}
	if slices.ContainsFunc(s.reg.contexts, func(c policyContext) bool { return c.pc.Name() == name }) {
		panic(fmt.Sprintf("sdk: duplicate policy context %q", name))
	}
	s.reg.contexts = append(s.reg.contexts, policyContext{pc: pc, active: active, failed: failed})
}

// activeContexts returns the providers the grant of orgID lets run, in
// registration order. Call it outside a transaction (gate).
func (s *Service) activeContexts(ctx context.Context, orgID uuid.UUID) []policyContext {
	var out []policyContext
	for _, c := range s.reg.contexts {
		if c.active(ctx, orgID) {
			out = append(out, c)
		}
	}
	return out
}

// contextAttrs calls pcs in order on a and merges their attributes: a
// provider that fails, panics or runs out of time gives none and is
// counted; a value contextValue refuses is dropped; a key two providers
// give is dropped (fail-closed).
func contextAttrs(ctx context.Context, pcs []policyContext, a sdk.Approval) map[string]any {
	out, given := map[string]any{}, map[string]int{}
	for _, c := range pcs {
		attrs, err := callContext(ctx, c.pc, a)
		if err != nil {
			slog.Warn("policy context failed", "provider", c.pc.Name())
			c.failed()
			continue
		}
		for k, v := range attrs {
			given[k]++
			if n, ok := contextValue(k, v); ok {
				out[k] = n
			}
		}
	}
	for k, n := range given {
		if n > 1 {
			delete(out, k)
		}
	}
	return out
}

// callContext is pc.Approval of a within sdk.PolicyContextTimeout; a panic
// or an answer after the deadline is an error.
// ponytail: a provider that ignores ctx holds the creation; run it in a
// goroutine if a module ever does.
func callContext(ctx context.Context, pc sdk.PolicyContext, a sdk.Approval) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, sdk.PolicyContextTimeout)
	defer cancel()
	attrs, err := contained(pc.Name(), func() (map[string]any, error) { return pc.Approval(ctx, a) })
	if err == nil {
		err = ctx.Err()
	}
	return attrs, err
}

// contextValue is v as context attribute k. Only risk, a Long (int or
// int64) of 0–100, is taken: this mirrors policy.ApprovalContextAttrs,
// which this domain may not import, so an attribute added only there is
// dropped here, never passed on.
func contextValue(k string, v any) (int64, bool) {
	var n int64
	switch v := v.(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	default:
		return 0, false
	}
	return n, k == "risk" && n >= 0 && n <= 100
}

// riskOf is the risk attribute of attrs; nil without one.
func riskOf(attrs map[string]any) *int {
	if n, ok := attrs["risk"].(int64); ok {
		return new(int(n))
	}
	return nil
}
