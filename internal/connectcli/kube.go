package connectcli

import (
	"crypto/tls"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/werbot/werbot/internal/clientauth"
)

// TypeKubernetes is the resource type of a cluster. Its local port speaks TLS
// and asks for a token, and werbot connect --vnet gives it no address.
const TypeKubernetes = "kubernetes"

// Kubeconfig is the kubectl configuration of the local port at addr, in JSON,
// which YAML readers take: the port's certificate and the token of the run.
// kubectl sends a token to an https server only.
func Kubeconfig(addr, token string, caPEM []byte) ([]byte, error) {
	type m = map[string]any
	const name = "werbot"
	return json.Marshal(m{
		"apiVersion": "v1", "kind": "Config", "current-context": name,
		"clusters": []m{{"name": name, "cluster": m{"server": "https://" + addr, "certificate-authority-data": caPEM}}},
		"users":    []m{{"name": name, "user": m{"token": token}}},
		"contexts": []m{{"name": name, "context": m{"cluster": name, "user": name}}},
	})
}

// clusterPort is what the local port of a cluster has besides its listener.
type clusterPort struct {
	tls    *tls.Config
	path   string // the temporary kubeconfig
	remove func() // deletes it
}

// newClusterPort makes the certificate of the port at addr and writes the
// kubeconfig with token: a file of mode 0600 in a new directory of this user,
// there until remove is called.
func newClusterPort(addr, token string) (*clusterPort, error) {
	conf, caPEM, err := localCert()
	if err != nil {
		return nil, err
	}
	data, err := Kubeconfig(addr, token, caPEM)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "werbot-kube-*") // mode 0700
	if err != nil {
		return nil, err
	}
	p := &clusterPort{tls: conf, path: filepath.Join(dir, "config"), remove: func() { _ = os.RemoveAll(dir) }}
	if err := clientauth.WriteFile(p.path, data); err != nil {
		p.remove()
		return nil, err
	}
	return p, nil
}
