package access

import (
	"fmt"

	"github.com/werbot/werbot/sdk"
)

// registry holds the approval rules, hooks and policy context providers of
// the modules, each with active, which tells whether its license lets it
// run now.
// ponytail: no mutex, written only during module Init, read after serving
// starts; add one if rules ever register at run time.
type registry struct {
	rules    map[string]gated[sdk.ApprovalRule]
	hooks    []gated[sdk.ApprovalHook]
	channels map[string]bool // the kinds of the approval channels
	contexts []policyContext
}

// gated is a registered value and whether its license lets it run now.
type gated[T any] struct {
	value  T
	active func() bool
}

// AddRule registers r under its name. It panics on an invalid name and a
// name already registered.
func (s *Service) AddRule(r sdk.ApprovalRule, active func() bool) {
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
func (s *Service) AddHook(h sdk.ApprovalHook, active func() bool) {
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

// Rule returns the rule named name; false when none is registered or its
// license does not let it run.
func (s *Service) Rule(name string) (sdk.ApprovalRule, bool) {
	r, ok := s.reg.rules[name]
	if !ok || !r.active() {
		return nil, false
	}
	return r.value, true
}

// ActiveHooks returns the hooks whose license lets them run, in
// registration order.
func (s *Service) ActiveHooks() []sdk.ApprovalHook {
	var out []sdk.ApprovalHook
	for _, h := range s.reg.hooks {
		if h.active() {
			out = append(out, h.value)
		}
	}
	return out
}
