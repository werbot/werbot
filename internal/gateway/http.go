package gateway

import (
	"net/http"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// newHTTPHandler serves /readyz (200 "ok" only while the tunnel is up with a
// snapshot, a slot is free and no drain runs; else 503 with the reason) and /metrics.
// While the modules hold up new sessions (Runtime.updatesStuck) a second line says
// so: the status stays, as running sessions go on. It names no module, anyone may
// read it.
func newHTTPHandler(p *Pipeline, reg *metrics.Registry) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if ok, reason := p.ready(); !ok {
			http.Error(w, reason, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
		if p.cfg.Runtime.updatesStuck() {
			_, _ = w.Write([]byte("\nmodule updates stuck, new sessions are refused\n"))
		}
	})
	mux.Handle("GET /metrics", reg.Handler())
	return mux
}

// ready is the /readyz state: a reason is "not_ready", "busy" or "draining".
func (p *Pipeline) ready() (bool, string) {
	switch {
	case p.active.isDraining():
		return false, "draining"
	case p.ctl.Policy() == nil || !p.ctl.Connected():
		return false, "not_ready"
	case p.active.used() >= p.cfg.MaxSessions:
		return false, "busy"
	}
	return true, ""
}
