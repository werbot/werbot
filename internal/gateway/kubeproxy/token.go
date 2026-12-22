package kubeproxy

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

// accountDir is where a pod has the token and the CA of its service account.
var accountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

var (
	// ErrNotInCluster is mode in_cluster on a gateway that runs in no pod.
	ErrNotInCluster = errors.New("gateway is not running in a cluster")
	errPodIdentity  = errors.New("gateway cannot use its own cluster identity (docs/kubernetes.md#modes)")
	errPodToken     = errors.New("the gateway cannot read its service account token")
)

// podUpstream is the API server of the cluster the gateway runs in, with the
// service account of its pod.
func podUpstream() (upstream, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT") // the kubelet sets them in every pod
	if host == "" || port == "" {
		return upstream{}, ErrNotInCluster
	}
	ca, err := os.ReadFile(filepath.Join(accountDir, "ca.crt"))
	if err != nil {
		return upstream{}, fmt.Errorf("kubernetes: the CA of the service account: %w", err)
	}
	if len(ca) == 0 { // "" would be the system roots
		return upstream{}, errors.New("kubernetes: the CA of the service account is empty")
	}
	u := &url.URL{Scheme: "https", Host: net.JoinHostPort(host, port)}
	tc, err := httpproxy.UpstreamTLS(u, string(ca), false, gateway.Secret{})
	return upstream{host: u, tls: tc, token: podToken}, err
}

// podToken is the token of the pod's service account. It is read for every
// request: the kubelet replaces the file before the token in it expires.
func podToken() (string, error) {
	b, err := os.ReadFile(filepath.Join(accountDir, "token"))
	token := strings.TrimSpace(string(b))
	if err != nil || !plain(token) {
		return "", errPodToken
	}
	return token, nil
}

// plain reports a text of visible ASCII characters without a space, which no
// header changes or ends at.
func plain(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' })
}
