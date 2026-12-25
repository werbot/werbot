package kubeproxy

import (
	"net/http"
	"slices"
	"strings"
)

// target is what a path of the API names: /api/v1/… or /apis/<group>/<version>/…
type target struct {
	watch               bool // by the old form /api/v1/watch/…
	resource, name, sub string
	behind              string // the first segment behind the subresource
}

// targetOf reads the canonical path as the API server does; the zero target is a
// path of no resource.
func targetOf(path string) target {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	prefix := map[string]int{"api": 2, "apis": 3}[parts[0]]
	if prefix == 0 || len(parts) <= prefix {
		return target{}
	}
	var t target
	parts = parts[prefix:]
	if parts[0] == "watch" {
		t.watch, parts = true, parts[1:]
	}
	if len(parts) > 2 && parts[0] == "namespaces" && parts[2] != "status" && parts[2] != "finalize" {
		parts = parts[2:]
	}
	for i, field := range []*string{&t.resource, &t.name, &t.sub, &t.behind} {
		if i < len(parts) {
			*field = parts[i]
		}
	}
	return t
}

// nodePaths are what a person may read of a node through its proxy subresource.
//
// They are a list of what passes, because the subresource leads to the whole API
// of the kubelet, which also runs a command in a container for a plain request
// and streams to one: an exec without a recorded child session. A list of the
// refused would miss what a kubelet of another version adds.
var nodePaths = []string{"metrics", "stats", "logs", "containerLogs", "pods", "runningpods", "healthz", "configz"}

// nodeRefused reports a request for t that the gateway does not pass to a node.
func nodeRefused(method string, t target) bool {
	return t.resource == "nodes" && t.sub == "proxy" &&
		(method != http.MethodGet && method != http.MethodHead || !slices.Contains(nodePaths, t.behind))
}

// relayed reports whether the status of an answer for t may be that of a server
// behind the API server: an application, or the kubelet that has the log.
func (t target) relayed() bool { return t.sub == "proxy" || t.resource == "pods" && t.sub == "log" }
