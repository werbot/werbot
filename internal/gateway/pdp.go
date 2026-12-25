package gateway

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/cedar-policy/cedar-go"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// PDP decides the operations of a running session against the current
// snapshot; *Policy is one, the session hooks bind it to the session.
type PDP interface {
	Decide(r AccessRequest) Decision
	Version() string
	QueryProfile(r AccessRequest) QueryProfile
}

var _ PDP = (*Policy)(nil)

// QueryProfile tells a database guard how much checking the operations of
// one subject on one resource need.
type QueryProfile struct {
	Rules         bool // the policy may deny an operation of the subject on the resource
	TextDependent bool // a custom Cedar policy may apply: a decision may depend on the text
}

// allClasses are the classes of shellclass, as a query probe.
var allClasses = classNames(shellclass.Classes())

func classNames(cs []shellclass.Class) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = string(c)
	}
	return out
}

// QueryProfile is the profile of the query request r (Action, User,
// Resource, IP and Kind set). The built-in rules depend only on the subject,
// the resource and whether the classes contain one of a list, so a probe
// with all of them that is allowed means no operation is denied.
// Custom Cedar that may apply to the action may read the text, tables or
// time: it always has rules. Custom Cedar scoped to other actions only never
// applies to r.
func (p *Policy) QueryProfile(r AccessRequest) QueryProfile {
	if p.customApplies(r.Action) {
		return QueryProfile{Rules: true, TextDependent: true}
	}
	r.Classes = allClasses
	return QueryProfile{Rules: !p.Decide(r).Allow}
}

// actionScope is the action scope of a custom policy: all actions, or the
// actions it names; "in" also matches an action the entities place under one.
type actionScope struct {
	all, in bool
	actions []cedar.EntityUID
}

// customScopes are the action scopes of the custom policies ("custom:*") of ps.
func customScopes(ps *cedar.PolicySet) []actionScope {
	var out []actionScope
	for id, pol := range ps.All() {
		if strings.HasPrefix(string(id), "custom:") {
			out = append(out, readActionScope(pol))
		}
	}
	return out
}

// readActionScope reads the action scope of pol from its Cedar JSON form.
func readActionScope(pol *cedar.Policy) actionScope {
	b, err := pol.MarshalJSON()
	if err != nil {
		return actionScope{all: true}
	}
	return scopeFromJSON(b)
}

// scopeFromJSON is the action scope of a policy in Cedar JSON form b; a
// scope it does not know, or an "in" that lists its actions under neither
// "entity" nor "entities", is all actions (fail closed).
func scopeFromJSON(b []byte) actionScope {
	var j struct {
		Action struct {
			Op       string
			Entity   *cedar.EntityUID
			Entities *[]cedar.EntityUID
		}
	}
	if json.Unmarshal(b, &j) != nil {
		return actionScope{all: true}
	}
	a := j.Action
	if a.Entity == nil && a.Entities == nil {
		return actionScope{all: true}
	}
	var actions []cedar.EntityUID
	if a.Entity != nil {
		actions = append(actions, *a.Entity)
	}
	if a.Entities != nil {
		actions = append(actions, *a.Entities...)
	}
	switch {
	case a.Op == "==" && len(actions) == 1:
		return actionScope{actions: actions}
	case a.Op == "in":
		return actionScope{in: true, actions: actions}
	default:
		return actionScope{all: true}
	}
}

// customApplies reports whether a custom policy of the snapshot may apply to
// action. When the snapshot entities hold the action (and so may give it
// parents), every "in" scope may apply.
func (p *Policy) customApplies(action string) bool {
	if p == nil {
		return false
	}
	uid := cedar.NewEntityUID("Werbot::Action", cedar.String(action))
	_, grouped := p.entities[uid]
	return slices.ContainsFunc(p.custom, func(s actionScope) bool {
		return s.all || s.in && grouped || slices.Contains(s.actions, uid)
	})
}
