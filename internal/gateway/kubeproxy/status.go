package kubeproxy

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

// Reasons of a Status, as the API server names them.
const (
	reasonBadRequest  = "BadRequest"
	reasonForbidden   = "Forbidden"
	reasonUnavailable = "ServiceUnavailable"
)

const errUnavailable = "werbot: kubernetes API unavailable"

// status is the Status object of the Kubernetes API, which its clients read as
// the error of a request.
type status struct {
	Kind       string   `json:"kind"`
	APIVersion string   `json:"apiVersion"`
	Metadata   struct{} `json:"metadata"`
	Status     string   `json:"status"`
	Message    string   `json:"message"`
	Reason     string   `json:"reason"`
	Code       int      `json:"code"`
}

// writeStatus answers a request in place of the API server.
func writeStatus(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set(gateway.AnswerMark, gateway.GatewayMark)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(status{Kind: "Status", APIVersion: "v1", Status: "Failure", Message: message, Reason: reason, Code: code}) // a failed write is a client that left
}

// unavailable answers a request the API server did not get or answer, with a
// cause of its own words: err names addresses of the cluster's network.
func unavailable(w http.ResponseWriter, err error) {
	writeStatus(w, http.StatusServiceUnavailable, reasonUnavailable, errUnavailable+cause(err))
}

func cause(err error) string {
	if errors.Is(err, httpproxy.ErrBrokeOff) {
		return ": its answer broke off"
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return ": its certificate is not trusted"
	}
	for _, own := range []error{errPodToken, errCredential} {
		if errors.Is(err, own) {
			return ": " + own.Error()
		}
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return ": no answer in time"
	}
	return ""
}
