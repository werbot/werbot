// Package cedarindex evaluates a Cedar policy set with only the policies
// that can match the request's principal. A binding (@id "binding:*", the
// policies policy.Compile writes for access bindings) whose principal
// scope is exactly `principal == E` or `principal in E` is indexed by E;
// every other policy is general and always evaluated. Cedar evaluates the
// principal scope first and stops at false without an error, so leaving
// out a binding whose scope cannot match changes neither the decision nor
// its reasons or errors.
package cedarindex

import (
	"encoding/json"
	"iter"
	"strings"

	"github.com/cedar-policy/cedar-go"
)

// bindingPrefix marks the policies policy.Compile writes for bindings.
const bindingPrefix = "binding:"

// The principal scopes a binding is indexed by.
const (
	userType = cedar.EntityType("Werbot::User")
	teamType = cedar.EntityType("Werbot::Team")
)

type entry struct {
	id cedar.PolicyID
	p  *cedar.Policy
}

// Set is a policy set indexed by principal scope. It is built once per
// compiled policy set and never changes.
type Set struct {
	general []entry
	eq, in  map[cedar.EntityUID][]entry // principal == key, principal in key
}

// New indexes ps.
func New(ps *cedar.PolicySet) *Set {
	s := &Set{eq: map[cedar.EntityUID][]entry{}, in: map[cedar.EntityUID][]entry{}}
	for id, p := range ps.All() {
		e := entry{id, p}
		switch op, key := principalScope(id, p); op {
		case "==":
			s.eq[key] = append(s.eq[key], e)
		case "in":
			s.in[key] = append(s.in[key], e)
		default:
			s.general = append(s.general, e)
		}
	}
	return s
}

// principalScope is the indexed scope of a binding: "==" with a user, "in"
// with a team; "" for anything else, which stays general (fail safe).
func principalScope(id cedar.PolicyID, p *cedar.Policy) (string, cedar.EntityUID) {
	if !strings.HasPrefix(string(id), bindingPrefix) {
		return "", cedar.EntityUID{}
	}
	op, e, ok := scope(p)
	switch {
	case ok && op == "==" && e.Type == userType, ok && op == "in" && e.Type == teamType:
		return op, e
	}
	return "", cedar.EntityUID{}
}

// scope is the principal scope of p when it is exactly an op and an entity.
func scope(p *cedar.Policy) (op string, e cedar.EntityUID, ok bool) {
	b, err := p.MarshalJSON()
	if err != nil {
		return "", e, false
	}
	var j struct {
		Principal map[string]json.RawMessage
	}
	ok = json.Unmarshal(b, &j) == nil && len(j.Principal) == 2 && j.Principal["entity"] != nil &&
		json.Unmarshal(j.Principal["op"], &op) == nil && json.Unmarshal(j.Principal["entity"], &e) == nil
	return op, e, ok
}

// Authorize is cedar.Authorize of the whole set, evaluating only the general
// policies, the bindings == req.Principal and the bindings in req.Principal
// or one of its ancestors in entities (Cedar's in).
func (s *Set) Authorize(entities cedar.EntityGetter, req cedar.Request) (cedar.Decision, cedar.Diagnostic) {
	return cedar.Authorize(view{s, req.Principal, ancestors(entities, req.Principal)}, entities, req)
}

// ancestors are the entities reachable from p through Parents in entities:
// the entities `p in` matches besides p itself.
func ancestors(entities cedar.EntityGetter, p cedar.EntityUID) []cedar.EntityUID {
	if entities == nil {
		return nil
	}
	var out []cedar.EntityUID
	seen := map[cedar.EntityUID]bool{p: true}
	for todo := []cedar.EntityUID{p}; len(todo) > 0; {
		cur := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		e, ok := entities.Get(cur)
		if !ok {
			continue
		}
		for parent := range e.Parents.All() {
			if !seen[parent] {
				seen[parent] = true
				out = append(out, parent)
				todo = append(todo, parent)
			}
		}
	}
	return out
}

// view is the policies of s that can match principal p with ancestors.
type view struct {
	s         *Set
	p         cedar.EntityUID
	ancestors []cedar.EntityUID
}

func (v view) All() iter.Seq2[cedar.PolicyID, *cedar.Policy] {
	return func(yield func(cedar.PolicyID, *cedar.Policy) bool) {
		lists := [][]entry{v.s.general, v.s.eq[v.p], v.s.in[v.p]}
		for _, a := range v.ancestors {
			lists = append(lists, v.s.in[a])
		}
		for _, l := range lists {
			for _, e := range l {
				if !yield(e.id, e.p) {
					return
				}
			}
		}
	}
}
