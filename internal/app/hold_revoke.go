package app

import (
	"net/http"
	"strings"

	"github.com/werbot/werbot/internal/orglife"
)

// notDelivered is the header of an answer to a change that is stored and has not
// reached everybody who has to know it: "gateways".
const notDelivered = "Werbot-Not-Delivered"

// warnUndelivered marks each answer of a held server to a change that may have ended an
// access: the gateways outside get it after the release, with their first snapshot.
// Everybody who changes something is told, not only who ended an access. gRPC sends a
// refusal with the status 200 too, so only the Connect protocol, which the web
// interface speaks, gets the header.
func (s *services) warnUndelivered(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.hold.held() && orglife.MayEndAccess(r.URL.Path) && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			w.Header().Set(notDelivered, "gateways")
			w = changeWriter{w}
		}
		next.ServeHTTP(w, r)
	})
}

// changeWriter takes notDelivered off a refusal: nothing was changed.
type changeWriter struct{ http.ResponseWriter }

func (w changeWriter) WriteHeader(status int) {
	if status != http.StatusOK {
		w.Header().Del(notDelivered)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w changeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
