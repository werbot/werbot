package kubeproxy_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

const (
	v135 = "v1.35.2"
	v136 = "v1.36.1"
	// noImpersonate is the error of a gateway that may act as nobody.
	noImpersonate = "gateway cannot impersonate users (docs/kubernetes.md#rbac)"
)

var (
	self     = []string{"uids", "userextras/werbot.io/session"}
	excessOf = map[string]kubetest.Rule{
		"excess:*":           {Verbs: []string{"*"}, Groups: []string{"*"}, Resources: []string{"*"}},
		"excess:escalate":    {Verbs: []string{"escalate"}, Groups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"clusterroles"}},
		"excess:bind":        {Verbs: []string{"bind"}, Groups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"clusterroles"}},
		"excess:nodes/proxy": {Verbs: []string{"get"}, Groups: []string{""}, Resources: []string{"nodes/proxy"}},
	}
)

// The prober finds the check by type assertion.
var _ gateway.ResourceChecker = kubeproxy.New()

// legacyRules and constrainedRules let the gateway act as every user, in groups.
func legacyRules(groups ...string) []kubetest.Rule {
	verb := []string{"impersonate"}
	return []kubetest.Rule{kubetest.CheckRule, {Verbs: verb, Groups: []string{""}, Resources: []string{"users"}},
		{Verbs: verb, Groups: []string{""}, Resources: []string{"groups"}, Names: groups},
		{Verbs: verb, Groups: []string{"authentication.k8s.io"}, Resources: self}}
}

func constrainedRules(groups ...string) []kubetest.Rule {
	verb, group := []string{"impersonate:user-info"}, []string{"authentication.k8s.io"}
	return []kubetest.Rule{kubetest.CheckRule, {Verbs: verb, Groups: group, Resources: append([]string{"users"}, self...)},
		{Verbs: verb, Groups: group, Resources: []string{"groups"}, Names: groups},
		{Verbs: []string{"impersonate-on:user-info:get"}, Groups: []string{"*"}, Resources: []string{"*"}},
		{Verbs: []string{"impersonate-on:user-info:get"}, Paths: []string{"*"}}}
}

// checkEnv is a cluster of version whose gateway has rules; the resource maps the
// groups devs and ops.
func checkEnv(t *testing.T, version string, rules ...kubetest.Rule) *env {
	t.Helper()
	return newEnv(t, kubetest.Options{Routes: kubetest.Rights(version, rules...)})
}

// check is the result for the cluster of e. Nothing of the cluster's free text and
// of the credential may be in it.
func (e *env) check(t *testing.T) gateway.ResourceCheck {
	t.Helper()
	before, closed := e.dials.n, e.countCloses()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	res := kubeproxy.New().CheckResource(ctx, resource(t, e.cfg), gateway.ResourceCheckInput{Primary: e.session.Secret, Dial: e.session.Dial})
	text := res.Error + res.Version + strings.Join(res.Warnings, " ")
	require.NotContains(t, text, kubetest.Marker)
	requireNone(t, text, "the result", string(e.session.Secret.Value))
	for _, v := range e.session.Secret.Values() {
		requireNone(t, text, "the result", string(v))
	}
	for _, r := range e.api.Requests() {
		require.Empty(t, r.User+r.UID+strings.Join(r.Groups, ""), "the gateway asks for itself")
	}
	// Judged by the gateway's end: the loopback of macOS can lose the reset that a close
	// with an unread answer sends, and the server hears of it 15 s later.
	require.Eventually(t, func() bool { return int(closed.Load()) == e.dials.n-before }, 5*time.Second, time.Millisecond, "the connections are closed")
	return res
}

func TestCheckLegacyRBAC(t *testing.T) {
	require.Equal(t, gateway.ResourceCheck{OK: true, Version: v135}, checkEnv(t, v135, legacyRules("devs", "ops")...).check(t))
	require.Equal(t, gateway.ResourceCheck{OK: true, Version: v136, Warnings: []string{"legacy_impersonation"}},
		checkEnv(t, v136, legacyRules("devs", "ops")...).check(t))
	require.Equal(t, gateway.ResourceCheck{OK: true, Version: v135}, checkEnv(t, v135, legacyRules()...).check(t), "a rule without names is every group")
}

func TestCheckConstrainedRBAC(t *testing.T) {
	rules := constrainedRules("devs", "ops")
	require.Equal(t, gateway.ResourceCheck{OK: true, Version: v136}, checkEnv(t, v136, rules...).check(t))
	require.Equal(t, []string{"legacy_impersonation"}, checkEnv(t, v136, append(rules, legacyRules("devs")...)...).check(t).Warnings,
		"the legacy verb beside the constrained one")
	for _, version := range []string{"v2.0.1", "v1.40.0-eks-1a2b3c"} {
		require.Equal(t, gateway.ResourceCheck{OK: true, Version: version}, checkEnv(t, version, rules...).check(t))
	}
	require.Equal(t, gateway.ResourceCheck{Error: noImpersonate, Version: v135}, checkEnv(t, v135, rules...).check(t),
		"the rules are there, but a server before 1.36 does not read them")
}

// Each right of a variant is needed, for every request has all of the identity; only
// the rule on users may name them.
func TestCheckNoImpersonate(t *testing.T) {
	require.Equal(t, gateway.ResourceCheck{Error: noImpersonate, Version: v135}, checkEnv(t, v135, kubetest.CheckRule).check(t))
	for version, rules := range map[string][]kubetest.Rule{v135: legacyRules(), v136: constrainedRules()} {
		require.True(t, checkEnv(t, version, rules...).check(t).OK)
		for i, r := range rules {
			for j := range r.Resources {
				if r.Resources[j] == "groups" || i == 0 {
					continue
				}
				less := slices.Clone(rules)
				less[i].Resources = slices.Delete(slices.Clone(r.Resources), j, j+1)
				got := checkEnv(t, version, less...).check(t)
				if r.Resources[j] == "users" || r.Resources[j] == "*" {
					require.True(t, got.OK, r.Resources[j])
					continue
				}
				require.Equal(t, noImpersonate, got.Error, r.Resources[j])
			}
			if r.Paths != nil {
				require.Equal(t, noImpersonate, checkEnv(t, version, slices.Delete(slices.Clone(rules), i, i+1)...).check(t).Error)
			}
		}
	}
}

func TestCheckMissingGroup(t *testing.T) {
	for version, rules := range map[string][]kubetest.Rule{v135: legacyRules("devs"), v136: constrainedRules("devs")} {
		require.Equal(t, gateway.ResourceCheck{Error: "gateway cannot impersonate group ops", Version: version}, checkEnv(t, version, rules...).check(t))
	}
	both := checkEnv(t, v136, append(constrainedRules("devs"), legacyRules("devs", "ops")...)...).check(t)
	require.True(t, both.OK, "the server falls back to the legacy verb")

	e := checkEnv(t, v135, legacyRules("none")...)
	e.cfg.GroupMap = nil
	require.True(t, e.check(t).OK, "a resource without groups")
	groups := make([]string, 200)
	for i := range groups {
		groups[i] = fmt.Sprintf("g%03d", i)
	}
	e = checkEnv(t, v135, legacyRules(groups[:199]...)...)
	e.cfg.GroupMap = nil
	for g := range slices.Chunk(groups, 32) {
		e.cfg.GroupMap = append(e.cfg.GroupMap, &kubernetesv1.GroupMapping{TeamId: "*", Groups: g})
	}
	require.Equal(t, "gateway cannot impersonate group g199", e.check(t).Error)
}

func TestCheckExcessRights(t *testing.T) {
	for name, rule := range excessOf {
		require.Equal(t, gateway.ResourceCheck{OK: true, Version: v135, Warnings: []string{name}},
			checkEnv(t, v135, append(legacyRules(), rule)...).check(t))
	}
	some := append(legacyRules(), excessOf["excess:nodes/proxy"], excessOf["excess:escalate"], excessOf["excess:bind"])
	require.Equal(t, []string{"excess:bind", "excess:escalate", "excess:nodes/proxy", "legacy_impersonation"}, checkEnv(t, v136, some...).check(t).Warnings)
	res := checkEnv(t, v135, kubetest.CheckRule, excessOf["excess:nodes/proxy"]).check(t)
	require.Equal(t, gateway.ResourceCheck{Error: noImpersonate, Version: v135, Warnings: []string{"excess:nodes/proxy"}}, res, "a failed check warns too")
}

// jwt is a token with the claims of a test only.
func jwt(claims string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(claims)) + "." + enc([]byte(newToken()))
}

func TestCheckLegacyToken(t *testing.T) {
	for claims, legacy := range map[string]bool{
		`{"iss":"kubernetes/serviceaccount","sub":"a"}`:              true,
		`{"iss":"kubernetes/serviceaccount","exp":4102444800}`:       true,
		`{"iss":"https://issuer.example.test","sub":"a"}`:            true,
		`{"iss":"https://issuer.example.test","exp":4102444800}`:     false,
		`{"iss":["https://issuer.example.test"],"exp":4102444800.5}`: false,
		`no claims`: false,
	} {
		e := checkEnv(t, v135, legacyRules()...)
		token := jwt(claims)
		e.api.SetToken(token)
		e.session.Secret = tokenConfig(token)
		res := e.check(t)
		require.True(t, res.OK)
		require.Equal(t, legacy, slices.Contains(res.Warnings, "legacy_token"), claims)
	}
	e := checkEnv(t, v135, legacyRules()...)
	require.Empty(t, e.check(t).Warnings, "a token that is no JWT")
	e.session.Secret = certConfig(e.api.CA.Issue(t, "gateway"))
	require.Equal(t, gateway.ResourceCheck{OK: true, Version: v135}, e.check(t))
	require.Equal(t, "gateway", e.api.Requests()[len(e.api.Requests())-1].Client, "signed in with the certificate")
}

// The check of mode in_cluster: refused on the embedded gateway before anything is
// read or dialed; else with the token of the pod, which is no kubeconfig's.
func TestCheckInClusterRefusedOnEmbedded(t *testing.T) {
	e := checkEnv(t, v135, legacyRules()...)
	token := jwt(`{"iss":"https://issuer.example.test"}`)
	e.api.SetToken(token)
	e.cfg.Mode, e.cfg.Server, e.cfg.CaPem = "", "", ""
	r, in := resource(t, e.cfg), gateway.ResourceCheckInput{Dial: e.session.Dial}
	require.Equal(t, gateway.ResourceCheck{Error: noPodIdentity}, kubeproxy.New().CheckResource(t.Context(), r, in), "without a token file")
	pod(t, e.api, token)
	require.Equal(t, gateway.ResourceCheck{Error: noPodIdentity}, kubeproxy.New().CheckResource(t.Context(), r, in))
	require.Zero(t, e.api.Conns())
	in.PodIdentity = true
	require.Equal(t, gateway.ResourceCheck{OK: true, Version: v135}, kubeproxy.New().CheckResource(t.Context(), r, in))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	require.Equal(t, gateway.ResourceCheck{Error: "gateway is not running in a cluster"}, kubeproxy.New().CheckResource(t.Context(), r, in))
}

// Without a credential there is nothing to check with: the probe has the word.
func TestCheckWithoutCredential(t *testing.T) {
	e := checkEnv(t, v135)
	e.session.Secret = gateway.Secret{}
	res := kubeproxy.New().CheckResource(t.Context(), resource(t, e.cfg), gateway.ResourceCheckInput{Dial: e.session.Dial})
	require.Equal(t, gateway.ResourceCheck{OK: true}, res)
	require.Zero(t, e.dials.n)
}

// The check goes only through its dialer, where the process has a proxy for the
// name of the cluster too.
func TestCheckDials(t *testing.T) {
	requireProxied(t, "https://"+kubetest.Host)
	e := checkEnv(t, v135, legacyRules()...)
	e.dials.to, e.cfg.Server = e.api.URL.Host, "https://"+kubetest.Host
	require.True(t, e.check(t).OK)
	for _, a := range e.dials.addrs {
		require.Equal(t, kubetest.Host+":443", a)
	}
	require.Equal(t, http.MethodGet+" /version", e.api.Requests()[0].Method+" "+e.api.Requests()[0].Path)
}
