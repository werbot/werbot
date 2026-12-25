package kubeproxy

import (
	"encoding/json"
	"mime"
	"net/http"
	"slices"
	"strings"
)

// applied is the annotation in which kubectl keeps a whole object as a text.
const applied = "last-applied-configuration"

// journalBody is what the querylog keeps of body, the body of the request r with
// the values of secret-named keys masked: JSON that is not for a path of Secret
// objects and holds none, without the annotation of kubectl apply, whose text has
// those values again; else "".
func journalBody(r *http.Request, body string) string {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "application/json" && !strings.HasSuffix(mt, "+json") {
		return ""
	}
	// Anywhere in the path: another API server behind a proxy path has them too.
	if slices.ContainsFunc(strings.Split(r.URL.Path, "/"), func(s string) bool { return strings.EqualFold(s, "secrets") }) {
		return ""
	}
	var v any
	if json.Unmarshal([]byte(body), &v) != nil || holdsSecret(v) {
		return ""
	}
	dropApplied(v)
	out, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(out)
}

// holdsSecret reports whether the JSON value v has an object of kind Secret or
// SecretList at any depth: a List has them, and so do the manifests that other
// objects carry.
func holdsSecret(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			if strings.EqualFold(k, "kind") && (e == "Secret" || e == "SecretList") || holdsSecret(e) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(t, holdsSecret)
	}
	return false
}

// dropApplied deletes the annotation of kubectl apply from the JSON value v at any
// depth, and the value of a JSON patch operation whose path names it.
func dropApplied(v any) {
	switch t := v.(type) {
	case map[string]any:
		if path, _ := t["path"].(string); strings.HasSuffix(path, applied) {
			delete(t, "value")
		}
		for k, e := range t {
			if strings.HasSuffix(k, "/"+applied) {
				delete(t, k)
			} else {
				dropApplied(e)
			}
		}
	case []any:
		for _, e := range t {
			dropApplied(e)
		}
	}
}
