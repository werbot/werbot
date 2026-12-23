package kubeproxy

import (
	"net/http"
	"strings"
)

// PodStream is what an upgrade to a subresource of a pod is for.
type PodStream struct{ Namespace, Pod, Verb string }

// podUpgrades serve the upgrades the gateway can answer for, by Verb. Each is
// refused until it is recorded or journaled.
var podUpgrades = map[string]func(*Handler, http.ResponseWriter, *http.Request, PodStream){
	"exec":        (*Handler).refusePodUpgrade,
	"attach":      (*Handler).refusePodUpgrade,
	"portforward": (*Handler).refusePodUpgrade,
}

// podStreamOf reads the canonical path of such an upgrade; false for any other
// path, also for one the API server might take for the same.
func podStreamOf(path string) (PodStream, bool) {
	rest, ok := strings.CutPrefix(path, "/api/v1/namespaces/")
	p := strings.Split(rest, "/")
	if !ok || len(p) != 4 || p[0] == "" || p[1] != "pods" || p[2] == "" || podUpgrades[p[3]] == nil {
		return PodStream{}, false
	}
	return PodStream{Namespace: p[0], Pod: p[2], Verb: p[3]}, true
}

// upgrade answers a request for path to switch protocols: what is no stream of a
// pod is refused.
func (h *Handler) upgrade(w http.ResponseWriter, r *http.Request, path string) {
	if p, ok := podStreamOf(path); ok {
		podUpgrades[p.Verb](h, w, r, p)
		return
	}
	h.refuseUpgrade(w, r)
}

func (h *Handler) refusePodUpgrade(w http.ResponseWriter, r *http.Request, _ PodStream) {
	h.refuseUpgrade(w, r)
}

func (h *Handler) refuseUpgrade(w http.ResponseWriter, r *http.Request) {
	h.refuse(w, r, http.StatusBadRequest, reasonBadRequest, errUpgrade)
}
