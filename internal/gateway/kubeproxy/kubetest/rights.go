package kubetest

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// Rule is a rule of a ClusterRole; "*" is any value, and no Names are all.
type Rule struct {
	Verbs, Groups, Resources, Names []string
	Paths                           []string // of the API server, in place of the resources
}

// CheckRule lets the client of a Server ask what it may do.
var CheckRule = Rule{Verbs: []string{"create"}, Groups: []string{"authorization.k8s.io"}, Resources: []string{"selfsubjectaccessreviews"}}

// Marker is in the answers of Rights where a real server has free text.
const Marker = "free-text-of-the-cluster"

// review is the question of a SelfSubjectAccessReview.
type review struct {
	Spec struct {
		ResourceAttributes    *question
		NonResourceAttributes *struct{ Path, Verb string }
	}
}

type question struct{ Verb, Group, Resource, Subresource, Name string }

// Rights are the routes of a Server of version whose client has rules, which it
// reads as the RBAC authorizer of kube-apiserver does (rbac/v1/evaluation_helpers.go).
func Rights(version string, rules ...Rule) map[string]http.HandlerFunc {
	var mu sync.Mutex // the reviews may come side by side
	return map[string]http.HandlerFunc{
		"GET /version": func(w http.ResponseWriter, _ *http.Request) {
			b, _ := json.Marshal(map[string]string{"gitVersion": version, "platform": Marker})
			writeJSON(w, http.StatusOK, string(b))
		},
		"POST /apis/authorization.k8s.io/v1/selfsubjectaccessreviews": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if !mayAsk(rules, question{Verb: "create", Group: "authorization.k8s.io", Resource: "selfsubjectaccessreviews"}) {
				writeJSON(w, http.StatusForbidden, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","message":"`+Marker+`","code":403}`)
				return
			}
			answerReview(w, r, rules)
		},
	}
}

func answerReview(w http.ResponseWriter, r *http.Request, rules []Rule) {
	var in review
	var allowed bool
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"BadRequest","code":400}`)
		return
	}
	switch q, p := in.Spec.ResourceAttributes, in.Spec.NonResourceAttributes; {
	case q != nil && p == nil:
		allowed = mayAsk(rules, *q)
	case p != nil && q == nil:
		allowed = slices.ContainsFunc(rules, func(rule Rule) bool { return has(rule.Verbs, p.Verb) && has(rule.Paths, p.Path) })
	default:
		writeJSON(w, http.StatusUnprocessableEntity, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Invalid","code":422}`)
		return
	}
	b, _ := json.Marshal(map[string]any{"kind": "SelfSubjectAccessReview", "apiVersion": "authorization.k8s.io/v1",
		"status": map[string]any{"allowed": allowed, "reason": Marker}})
	writeJSON(w, http.StatusCreated, string(b))
}

func mayAsk(rules []Rule, q question) bool {
	res := q.Resource
	if q.Subresource != "" {
		res += "/" + q.Subresource
	}
	return slices.ContainsFunc(rules, func(r Rule) bool {
		return has(r.Verbs, q.Verb) && has(r.Groups, q.Group) && (has(r.Resources, res) || q.Subresource != "" && slices.Contains(r.Resources, "*/"+q.Subresource)) &&
			(len(r.Names) == 0 || slices.Contains(r.Names, q.Name))
	})
}

func has(of []string, v string) bool {
	return slices.ContainsFunc(of, func(o string) bool { return o == "*" || o == v && !strings.Contains(o, "*") })
}
