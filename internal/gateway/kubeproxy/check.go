package kubeproxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/internal/gateway"
)

// CheckResource asks the API server of r what the gateway's own account may do
// there: act as the users of Werbot in every mapped group, and nothing an
// impersonating account does not need. A kubeconfig resource without a credential
// has nothing to check.
func (*Connector) CheckResource(ctx context.Context, r gateway.Resource, in gateway.ResourceCheckInput) gateway.ResourceCheck {
	cfg, err := configOf(r)
	if err != nil {
		return gateway.ResourceCheck{Error: err.Error()}
	}
	if modeOf(cfg) == kubernetes.ModeKubeconfig && len(in.Primary.Value) == 0 {
		return gateway.ResourceCheck{OK: true}
	}
	c, err := NewCluster(cfg, Access{Secret: in.Primary, Dial: in.Dial, PodIdentity: in.PodIdentity})
	if err != nil {
		return gateway.ResourceCheck{Error: err.Error()}
	}
	c.tr.IdleConnTimeout = time.Second // for a connection that Close finds with the end of a request
	defer c.Close()
	h, err := healthOf(ctx, c, cfg)
	switch {
	case errors.Is(err, errReview):
		return gateway.ResourceCheck{Error: err.Error(), Version: h.version}
	case err != nil: // which may name an address of the cluster's network
		return gateway.ResourceCheck{Error: errUnavailable + cause(err), Version: h.version}
	}
	h.legacyToken = legacyToken(in.Primary)
	return h.result()
}

// variant is one of the two ways the API server lets an account act as others. A
// request passes when one variant allows all of its identity.
type variant struct {
	needs   []right // of every request
	confirm []wish  // the first is the right on every user
	groups  right   // with the name of each group
}

// wish is a right whose absence is no fault but a warning: a role may limit it in a
// way that the question about all of it does not see, or have forgotten it.
type wish struct {
	right   right
	warning string
}

const (
	usersUnconfirmed    = "users_unconfirmed"    // the rule on users names them
	requestsUnconfirmed = "requests_unconfirmed" // the users may act on some resources, or in some namespaces only
)

const authentication = "authentication.k8s.io"

// The rules of deploy/helm/werbot-gateway/templates/rbac.yaml.
var (
	legacy = variant{
		confirm: []wish{{right{verb: "impersonate", resource: "users"}, usersUnconfirmed}},
		groups:  right{verb: "impersonate", resource: "groups"},
		needs: []right{
			{verb: "impersonate", group: authentication, resource: "uids"},
			{verb: "impersonate", group: authentication, resource: "userextras", subresource: "werbot.io/session"},
		}}
	// constrained is read since Kubernetes 1.36. It also limits what an acting
	// account may do: no client works without the discovery at /api, and pods stand
	// for the resources.
	constrained = variant{
		confirm: []wish{
			{right{verb: "impersonate:user-info", group: authentication, resource: "users"}, usersUnconfirmed},
			{right{verb: "impersonate-on:user-info:get", resource: "pods"}, requestsUnconfirmed},
		},
		groups: right{verb: "impersonate:user-info", group: authentication, resource: "groups"},
		needs: []right{
			{verb: "impersonate:user-info", group: authentication, resource: "uids"},
			{verb: "impersonate:user-info", group: authentication, resource: "userextras", subresource: "werbot.io/session"},
			{verb: "impersonate-on:user-info:get", path: "/api"},
		}}
	// excessRights are rights the gateway does not need; the first has all others in it.
	excessRights = []right{
		{verb: "*", group: "*", resource: "*"},
		{verb: "bind", group: "rbac.authorization.k8s.io", resource: "clusterroles"},
		{verb: "escalate", group: "rbac.authorization.k8s.io", resource: "clusterroles"},
		{verb: "get", resource: "nodes", subresource: "proxy"},
	}
	excessNames = []string{"excess:*", "excess:bind", "excess:escalate", "excess:nodes/proxy"}
)

// grant is what a variant allows whose needs are met.
type grant struct {
	unconfirmed []string // the warnings of its wishes that are not met
	missing     []string // the groups it does not allow
}

// better reports whether g is the grant to report rather than o.
func (g *grant) better(o *grant) bool {
	return o == nil || len(g.missing) < len(o.missing) ||
		len(g.missing) == len(o.missing) && len(g.unconfirmed) == 0
}

// health is what the check found.
type health struct {
	version     string // of the API server, as it names itself
	behaves     string // the version whose rules it follows
	best        *grant // nil: the gateway can act as nobody
	legacyVerb  bool   // the legacy variant is granted, or its right on every user
	legacyToken bool
	excess      []string
}

// healthOf asks c for its version, then for the rights of the gateway.
func healthOf(ctx context.Context, c *Cluster, cfg *kubernetesv1.Config) (h health, err error) {
	if h.version, h.behaves, err = c.version(ctx); err != nil {
		return h, err
	}
	groups := mappedGroups(cfg)
	if since, known := since136(h.behaves); since || !known { // an older server grants the verb and never reads it
		if h.best, _, err = c.grant(ctx, constrained, groups); err != nil {
			return h, err
		}
	}
	old, users, err := c.grant(ctx, legacy, groups)
	if err != nil {
		return h, err
	}
	h.legacyVerb = old != nil || users
	if old != nil && old.better(h.best) {
		h.best = old
	}
	h.excess, err = c.excess(ctx)
	return h, err
}

// excess are the names of the excessRights the gateway has.
func (c *Cluster) excess(ctx context.Context) ([]string, error) {
	has, err := c.may(ctx, excessRights)
	if err != nil {
		return nil, err
	}
	var out []string
	for i, name := range excessNames {
		if has[i] {
			out = append(out, name)
		}
	}
	if has[0] {
		out = out[:1]
	}
	return out, nil
}

// grant is what v allows, nil when a need is not met, and whether its right on
// every user is granted.
func (c *Cluster) grant(ctx context.Context, v variant, groups []string) (g *grant, users bool, err error) {
	asked := slices.Clone(v.needs)
	for _, w := range v.confirm {
		asked = append(asked, w.right)
	}
	has, err := c.may(ctx, asked)
	if err != nil {
		return nil, false, err
	}
	needs, confirmed := has[:len(v.needs)], has[len(v.needs):]
	if slices.Contains(needs, false) {
		return nil, confirmed[0], nil
	}
	g = &grant{}
	for i, w := range v.confirm {
		if !confirmed[i] {
			g.unconfirmed = append(g.unconfirmed, w.warning)
		}
	}
	g.missing, err = c.missing(ctx, v.groups, groups)
	return g, confirmed[0], err
}

// result is h as the resource shows it.
func (h health) result() gateway.ResourceCheck {
	out := gateway.ResourceCheck{OK: true, Warnings: h.excess, Version: h.version}
	if since, _ := since136(h.behaves); since && h.legacyVerb {
		out.Warnings = append(out.Warnings, "legacy_impersonation")
	}
	if h.legacyToken {
		out.Warnings = append(out.Warnings, "legacy_token")
	}
	switch {
	case h.best == nil:
		out.OK, out.Error = false, "gateway cannot impersonate users (docs/kubernetes.md#rbac)"
		return out
	case len(h.best.missing) > 0:
		out.OK, out.Error = false, "gateway cannot impersonate group "+h.best.missing[0]
	}
	out.Warnings = append(out.Warnings, h.best.unconfirmed...)
	slices.Sort(out.Warnings)
	return out
}

// mappedGroups are the groups of all teams, sorted, each once.
func mappedGroups(cfg *kubernetesv1.Config) []string {
	var out []string
	for _, m := range cfg.GetGroupMap() {
		out = append(out, m.GetGroups()...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// since136 reports a server that reads the constrained verbs; not known for a
// version that is none.
func since136(version string) (since, known bool) {
	var major, minor int
	n, _ := fmt.Sscanf(version, "v%d.%d", &major, &minor)
	return n == 2 && (major > 1 || minor >= 36), n == 2
}

// legacyToken reports a kubeconfig token that does not expire: one of a Secret of
// Kubernetes before 1.24 or made by hand. The signature is the API server's
// concern.
func legacyToken(s gateway.Secret) bool {
	auth, err := kubernetes.ParseKubeconfig(s.Value)
	parts := strings.Split(auth.Token, ".")
	if err != nil || len(parts) != 3 {
		return false
	}
	var claims struct{ Iss, Exp any }
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(b, &claims) != nil {
		return false
	}
	return claims.Iss == "kubernetes/serviceaccount" || claims.Exp == nil
}
