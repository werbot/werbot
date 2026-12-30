//go:build linux || darwin

package vnet

import (
	"fmt"
	"io"

	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connectcli"
)

// resourcesOf keeps the resources the caller may connect to now that have a
// stream or datagram kind: only those get an address. A cluster gets none: the
// gateway opens one only through a port that asks for a token.
func resourcesOf(list []*werbotv1.AccessibleResource) []Resource {
	var out []Resource
	for _, a := range list {
		id, err := uuid.Parse(a.GetId())
		r := Resource{ID: id, Name: a.GetName(), Kinds: a.GetKinds(),
			SSHAddress: a.GetSshAddress(), WSURL: a.GetWsUrl(), RelayURL: a.GetRelayUrl(), HostKey: a.GetHostKey()}
		if err == nil && a.GetAllowed() && a.GetType() != connectcli.TypeKubernetes && protos(r) != nil {
			out = append(out, r)
		}
	}
	return out
}

// tellClusters says, once for each cluster the caller may connect to, why it
// has no address; told holds the ids said.
func tellClusters(out io.Writer, told map[string]bool, list []*werbotv1.AccessibleResource) {
	for _, a := range list {
		if a.GetAllowed() && a.GetType() == connectcli.TypeKubernetes && !told[a.GetId()] {
			told[a.GetId()] = true
			_, _ = fmt.Fprintf(out, "%s: no address: a cluster opens with werbot connect %[1]s or werbot kube login %[1]s\n", a.GetName())
		}
	}
}
