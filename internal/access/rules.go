package access

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// registry holds the approval rules, hooks and policy context providers of
// the modules, each with its gate.
// ponytail: no mutex, written only during module Init, read after serving
// starts; add one if rules ever register at run time.
type registry struct {
	rules    map[string]gated[sdk.ApprovalRule]
	hooks    []gated[sdk.ApprovalHook]
	channels map[string]bool // the kinds of the approval channels
	contexts []policyContext
}

// gate tells whether the grant of orgID lets a module value run now. It may
// ask the source of plans, which may need a connection: a transaction asks a
// gate only after warm.
type gate func(ctx context.Context, orgID uuid.UUID) bool

// gated is a registered value and its gate.
type gated[T any] struct {
	value  T
	active gate
}

// warm asks the gates of the rules and hooks about orgID, so that a
// transaction that opens next finds the plan of orgID cached.
func (r registry) warm(ctx context.Context, orgID uuid.UUID) {
	for _, g := range r.rules {
		g.active(ctx, orgID)
	}
	for _, g := range r.hooks {
		g.active(ctx, orgID)
	}
}

// AddRule registers r under its name. It panics on an invalid name and a
// name already registered.
func (s *Service) AddRule(r sdk.ApprovalRule, active func(ctx context.Context, orgID uuid.UUID) bool) {
	name := r.Name()
	if !sdk.ValidRuleName(name) {
		panic(fmt.Sprintf("sdk: invalid approval rule name %q", name))
	}
	if _, ok := s.reg.rules[name]; ok {
		panic(fmt.Sprintf("sdk: duplicate approval rule %q", name))
	}
	if s.reg.rules == nil {
		s.reg.rules = map[string]gated[sdk.ApprovalRule]{}
	}
	s.reg.rules[name] = gated[sdk.ApprovalRule]{value: r, active: active}
}

// AddHook registers h after the hooks already registered.
func (s *Service) AddHook(h sdk.ApprovalHook, active func(ctx context.Context, orgID uuid.UUID) bool) {
	s.reg.hooks = append(s.reg.hooks, gated[sdk.ApprovalHook]{value: h, active: active})
}

// AddChannelKind registers the kind of an approval channel: votes with that
// via need chat approval. It panics on a kind that is not a valid via or is
// reserved, and on a kind already registered.
func (s *Service) AddChannelKind(kind string) {
	if !sourceName.MatchString(kind) || kind == sdk.ViaUI || kind == sdk.ViaOnCall {
		panic(fmt.Sprintf("sdk: invalid approval channel %q", kind))
	}
	if s.reg.channels[kind] {
		panic(fmt.Sprintf("sdk: duplicate approval channel %q", kind))
	}
	if s.reg.channels == nil {
		s.reg.channels = map[string]bool{}
	}
	s.reg.channels[kind] = true
}

// Rule returns the rule named name; false when none is registered or the
// grant of orgID does not let it run.
func (s *Service) Rule(ctx context.Context, orgID uuid.UUID, name string) (sdk.ApprovalRule, bool) {
	r, ok := s.reg.rules[name]
	if !ok || !r.active(ctx, orgID) {
		return nil, false
	}
	return r.value, true
}

// ActiveHooks returns the hooks the grant of orgID lets run, in registration
// order.
func (s *Service) ActiveHooks(ctx context.Context, orgID uuid.UUID) []sdk.ApprovalHook {
	var out []sdk.ApprovalHook
	for _, h := range s.reg.hooks {
		if h.active(ctx, orgID) {
			out = append(out, h.value)
		}
	}
	return out
}
