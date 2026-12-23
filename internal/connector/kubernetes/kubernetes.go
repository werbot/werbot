// Package kubernetes registers the "kubernetes" resource type: a cluster
// reached through the apps domain of its pool.
package kubernetes

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TypeName is the registry name of the type.
const TypeName = "kubernetes"

// Modes of a config: how the gateway reaches the cluster.
const (
	ModeInCluster  = "in_cluster"
	ModeKubeconfig = "kubeconfig"
	ModeEKS        = "eks"
	ModeGKE        = "gke"
	ModeAKS        = "aks"
)

const (
	// AllTeams is the team of a group mapping that holds for everyone.
	AllTeams = "*"
	// InClusterHost is the apiserver of mode in_cluster.
	InClusterHost = "kubernetes.default.svc"
)

const (
	defaultPort  = 443
	maxServer    = 2048
	maxCAPEM     = 16384
	maxMappings  = 64
	maxGroups    = 32
	maxGroupName = 253
	// systemPrefix starts the names of the groups Kubernetes itself gives rights.
	systemPrefix = "system:"
)

func init() {
	kinds := []connector.Kind{connector.KindHTTP, connector.KindStream}
	connector.Register(connector.Type{
		Name:         TypeName,
		Category:     connector.CategoryContainers,
		NewConfig:    func() proto.Message { return &kubernetesv1.Config{} },
		Validate:     Validate,
		Credentials:  []connector.CredentialKind{connector.CredentialKubeconfig},
		Actions:      []string{"kubernetes.connect", "kubernetes.exec", "kubernetes.shell"}, // connect first: callers use Actions[0]
		Level:        "L2",
		Kinds:        kinds,
		Recorded:     kinds,
		RecordFormat: connector.RecordQuerylog,
		Endpoint:     Endpoint,
		PrimaryCheck: true,
	})
}

// Endpoint is the host and port of the apiserver of a validated
// *kubernetesv1.Config.
func Endpoint(m proto.Message) connector.Endpoint {
	c := m.(*kubernetesv1.Config)
	if c.GetMode() != ModeKubeconfig {
		return connector.HostPortEndpoint(InClusterHost, 0, defaultPort)
	}
	u, _ := url.Parse(c.GetServer()) // Validate parsed it
	port, _ := strconv.ParseUint(u.Port(), 10, 16)
	return connector.HostPortEndpoint(u.Hostname(), uint32(port), defaultPort)
}

// Validate checks a *kubernetesv1.Config and sets mode "" to in_cluster. The
// error names the invalid field; a mode that needs a cloud connector is a
// failed precondition.
func Validate(m proto.Message) error {
	c, ok := m.(*kubernetesv1.Config)
	if !ok {
		return fmt.Errorf("kubernetes: unexpected config type %T", m)
	}
	c.Mode = cmp.Or(c.GetMode(), ModeInCluster)
	if err := validateMode(c); err != nil {
		return err
	}
	if c.GetSlug() != "" && !connector.ValidLabel(c.GetSlug()) {
		return errors.New("kubernetes: slug must be a DNS label")
	}
	return validateGroupMap(c)
}

// validateMode checks the mode and the address fields it takes.
func validateMode(c *kubernetesv1.Config) error {
	switch m := c.GetMode(); m {
	case ModeInCluster:
		if c.GetServer() != "" || c.GetCaPem() != "" {
			return errors.New("kubernetes: server is set by the cluster in in_cluster mode")
		}
		return nil
	case ModeKubeconfig:
		return cmp.Or(validateServer(c.GetServer()), validateCAPEM(c.GetCaPem()))
	case ModeEKS, ModeGKE, ModeAKS:
		return fmt.Errorf("%w: mode %s requires a cloud connector (not available yet)", apperr.ErrFailedPrecondition, m)
	}
	return errors.New("kubernetes: unknown mode")
}

func validateServer(s string) error {
	if s == "" {
		return errors.New("kubernetes: server is required")
	}
	bad := errors.New("kubernetes: server must be an https URL")
	if len(s) > maxServer || strings.ContainsAny(s, "?#") {
		return bad
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || !connector.ValidHost(u.Hostname()) {
		return bad
	}
	if n, err := strconv.ParseUint(cmp.Or(u.Port(), "443"), 10, 16); err != nil || n == 0 {
		return bad
	}
	return nil
}

// validateCAPEM checks the CA of the apiserver; empty is the system roots.
func validateCAPEM(pem string) error {
	if len(pem) > maxCAPEM || !connector.ValidCAPEM(pem, false) {
		return errors.New("kubernetes: invalid ca_pem")
	}
	return nil
}

func validateGroupMap(c *kubernetesv1.Config) error {
	if len(c.GetGroupMap()) > maxMappings {
		return errors.New("kubernetes: group_map has more than 64 entries")
	}
	for _, m := range c.GetGroupMap() {
		if err := validateMapping(m, c.GetAllowSystemGroups()); err != nil {
			return err
		}
	}
	return nil
}

func validateMapping(m *kubernetesv1.GroupMapping, allowSystem bool) error {
	// Only the canonical form: the gateway compares the same string.
	if t := m.GetTeamId(); t != AllTeams {
		if id, err := uuid.Parse(t); err != nil || id.String() != t {
			return errors.New("kubernetes: invalid group_map team_id")
		}
	}
	if n := len(m.GetGroups()); n == 0 || n > maxGroups {
		return errors.New("kubernetes: a group_map entry has 1 to 32 groups")
	}
	for _, g := range m.GetGroups() {
		if err := checkGroup(g, allowSystem); err != nil {
			return err
		}
	}
	return nil
}

// checkGroup refuses a group name that is not safe to send. A space at an end
// is refused because an HTTP header loses it, which would turn a name into
// another one, a "system:" name included.
func checkGroup(g string, allowSystem bool) error {
	if n := utf8.RuneCountInString(g); n == 0 || n > maxGroupName ||
		strings.TrimSpace(g) != g || strings.ContainsFunc(g, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return errors.New("kubernetes: a group is 1 to 253 printable characters without a space at an end")
	}
	if !allowSystem && strings.HasPrefix(g, systemPrefix) {
		return fmt.Errorf("kubernetes: group %s is a system group; enable allow_system_groups", g)
	}
	return nil
}

// Groups are the cluster groups of a member of teamIDs: those of the entries
// of "*" and of the teams, sorted, each once. It checks every name again, so a
// config that never passed Validate gives no group Validate would refuse.
func Groups(cfg *kubernetesv1.Config, teamIDs []uuid.UUID) ([]string, error) {
	teams := map[string]bool{AllTeams: true}
	for _, id := range teamIDs {
		teams[id.String()] = true
	}
	var out []string
	for _, m := range cfg.GetGroupMap() {
		if !teams[m.GetTeamId()] {
			continue
		}
		for _, g := range m.GetGroups() {
			if err := checkGroup(g, cfg.GetAllowSystemGroups()); err != nil {
				return nil, err
			}
			out = append(out, g)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
