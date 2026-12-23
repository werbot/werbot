package kubeproxy

import (
	"errors"
	"net/http"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/internal/gateway"
)

// Identity is whom the requests of a session act as in the cluster, and the
// session itself, which the cluster's audit log names.
type Identity struct {
	User, UID string
	Groups    []string // sorted, each once
	Session   string
}

// NewIdentity is the identity of the user of s: werbot:<login> in the groups cfg
// gives the user's teams. A config that never passed Validate is an error where
// Validate would refuse a group.
func NewIdentity(s *gateway.Session, cfg *kubernetesv1.Config) (Identity, error) {
	if !plain(s.User.Login) {
		return Identity{}, errors.New("kubernetes: the login cannot name a cluster user")
	}
	groups, err := kubernetes.Groups(cfg, s.User.TeamIDs)
	if err != nil {
		return Identity{}, err
	}
	return Identity{User: "werbot:" + s.User.Login, UID: s.User.ID.String(), Groups: groups, Session: s.ID.String()}, nil
}

// actsIn is whom h acts as for a request of s: its own session or a child of it.
func (h *Handler) actsIn(s *gateway.Session) Identity {
	return Identity{User: h.acts.User, UID: h.acts.UID, Groups: h.acts.Groups, Session: s.ID.String()}
}

// headers are the impersonation headers of id. They must be set after the
// hop-by-hop headers of the client are removed: its Connection header could name
// them, and a request without them acts as the gateway itself.
func (id Identity) headers() http.Header {
	h := http.Header{
		"Impersonate-User": {id.User}, "Impersonate-Uid": {id.UID},
		"Impersonate-Extra-werbot.io%2Fsession": {id.Session}, // the key is percent-encoded in the name
	}
	if len(id.Groups) > 0 {
		h["Impersonate-Group"] = id.Groups
	}
	return h
}

// refuseAgent refuses the session of an agent, whatever its policy.
func refuseAgent(s *gateway.Session) error {
	if s.User.Agent != nil {
		return errors.New("agents cannot use kubernetes resources yet")
	}
	return nil
}
