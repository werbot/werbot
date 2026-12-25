package kubeproxy_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// variantRules are the rules of one variant whose rule on users has the names of
// users ("*": every user, "": no rule at all).
func variantRules(rules []kubetest.Rule, users string) []kubetest.Rule {
	var out []kubetest.Rule
	for _, r := range rules {
		i := slices.Index(r.Resources, "users")
		if i < 0 || users == "*" {
			out = append(out, r)
			continue
		}
		rest := r
		if rest.Resources = slices.Delete(slices.Clone(r.Resources), i, i+1); len(rest.Resources) > 0 {
			out = append(out, rest)
		}
		if users != "" {
			r.Resources, r.Names = []string{"users"}, []string{users}
			out = append(out, r)
		}
	}
	return out
}

// A rule on users that names them, or is missing, cannot be told from here: the
// resource is ok with a warning, unless another variant allows every user.
func TestCheckUsersUnconfirmed(t *testing.T) {
	const (
		unconfirmed = "users_unconfirmed"
		legacyWarn  = "legacy_impersonation"
		alice       = "werbot:alice"
	)
	with := func(constrained, legacy string) []kubetest.Rule { // "-": not at all
		out := []kubetest.Rule{kubetest.CheckRule}
		if constrained != "-" {
			out = append(out, variantRules(constrainedRules(), constrained)...)
		}
		if legacy != "-" {
			out = append(out, variantRules(legacyRules(), legacy)...)
		}
		return out
	}
	for _, c := range []struct {
		version, constrained, legacy string
		warnings                     []string
	}{
		{v135, "-", "*", nil},
		{v135, "-", alice, []string{unconfirmed}},
		{v135, "-", "", []string{unconfirmed}},
		{v135, "*", alice, []string{unconfirmed}},
		{v136, "-", "*", []string{legacyWarn}},
		{v136, "-", alice, []string{legacyWarn, unconfirmed}},
		{v136, "*", "-", nil},
		{v136, alice, "-", []string{unconfirmed}},
		{v136, "", "-", []string{unconfirmed}},
		{v136, "*", "*", []string{legacyWarn}},
		{v136, "*", alice, []string{legacyWarn}},
		{v136, alice, "*", []string{legacyWarn}},
		{v136, alice, alice, []string{legacyWarn, unconfirmed}},
	} {
		require.Equal(t, gateway.ResourceCheck{OK: true, Version: c.version, Warnings: c.warnings},
			checkEnv(t, c.version, with(c.constrained, c.legacy)...).check(t), "%+v", c)
	}
	users := kubetest.Rule{Verbs: []string{"impersonate"}, Groups: []string{""}, Resources: []string{"users"}}
	require.Equal(t, gateway.ResourceCheck{Error: noImpersonate, Version: v135}, checkEnv(t, v135, kubetest.CheckRule, users).check(t),
		"users alone are no variant")
	require.Equal(t, gateway.ResourceCheck{OK: true, Version: v136, Warnings: []string{legacyWarn}},
		checkEnv(t, v136, append(constrainedRules(), users)...).check(t), "the legacy verb without the rest of its variant")
	named := variantRules(legacyRules("devs", "ops"), alice)
	require.Equal(t, gateway.ResourceCheck{OK: true, Version: v136, Warnings: []string{legacyWarn, unconfirmed}},
		checkEnv(t, v136, append(constrainedRules("devs"), named...)...).check(t), "only the variant without a confirmed user has all groups")
}

// A rule that lets users act on some resources, or in some namespaces only, does not
// count for a question about all namespaces: such a role is ok with a warning, as one
// where the rule is missing, unless the legacy variant is granted in full.
func TestCheckRequestsUnconfirmed(t *testing.T) {
	const (
		requests   = "requests_unconfirmed"
		users      = "users_unconfirmed"
		legacyWarn = "legacy_impersonation"
		alice      = "werbot:alice"
	)
	narrow := func(user string) []kubetest.Rule {
		return slices.DeleteFunc(variantRules(constrainedRules("devs", "ops"), user), func(r kubetest.Rule) bool { return slices.Contains(r.Resources, "*") })
	}
	for name, c := range map[string]struct {
		version  string
		rules    []kubetest.Rule
		warnings []string
	}{
		"every resource":               {v136, constrainedRules(), nil},
		"narrow":                       {v136, narrow("*"), []string{requests}},
		"narrow, users by name":        {v136, narrow(alice), []string{requests, users}},
		"legacy in full":               {v136, append(narrow("*"), legacyRules()...), []string{legacyWarn}},
		"legacy, users by name":        {v136, append(narrow("*"), variantRules(legacyRules(), alice)...), []string{legacyWarn, requests}},
		"both by name":                 {v136, append(narrow(alice), variantRules(legacyRules(), alice)...), []string{legacyWarn, requests, users}},
		"legacy without a group":       {v136, append(narrow("*"), legacyRules("devs")...), []string{legacyWarn, requests}},
		"a server before 1.36, legacy": {v135, append(narrow("*"), legacyRules()...), nil},
	} {
		require.Equal(t, gateway.ResourceCheck{OK: true, Version: c.version, Warnings: c.warnings}, checkEnv(t, c.version, c.rules...).check(t), name)
	}
	noAPI := slices.DeleteFunc(constrainedRules(), func(r kubetest.Rule) bool { return r.Paths != nil })
	require.Equal(t, gateway.ResourceCheck{Error: noImpersonate, Version: v136}, checkEnv(t, v136, noAPI...).check(t))
}
