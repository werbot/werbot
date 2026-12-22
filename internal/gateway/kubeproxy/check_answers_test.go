package kubeproxy_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

const (
	reviews    = "POST /apis/authorization.k8s.io/v1/selfsubjectaccessreviews"
	noReview   = "the cluster did not say what the gateway may do (docs/kubernetes.md#rbac)"
	noAnswer   = "werbot: kubernetes API unavailable"
	refusedKey = noAnswer + ": the cluster refused the gateway's credential"
)

// says answers with code and body.
func says(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// What the cluster answers names no result: its text is in none, and one that is
// too long or not understood is no right.
func TestCheckAnswers(t *testing.T) {
	const allowed = `{"status":{"allowed":true,"reason":"` + kubetest.Marker + `"}`
	for name, c := range map[string]struct {
		route string
		h     http.HandlerFunc
		want  gateway.ResourceCheck
	}{
		"as it should be":       {reviews, says(201, allowed+"}"), gateway.ResourceCheck{OK: true, Version: v135, Warnings: []string{"excess:*"}}},
		"review refused":        {reviews, says(403, allowed+"}"), gateway.ResourceCheck{Error: noReview, Version: v135}},
		"review redirected":     {reviews, http.RedirectHandler("https://other.example.test/", http.StatusTemporaryRedirect).ServeHTTP, gateway.ResourceCheck{Error: noReview, Version: v135}},
		"review not JSON":       {reviews, says(201, kubetest.Marker), gateway.ResourceCheck{Error: noReview, Version: v135}},
		"review too long":       {reviews, says(201, allowed+strings.Repeat(" ", 1<<20)+"}"), gateway.ResourceCheck{Error: noReview, Version: v135}},
		"review denied":         {reviews, says(201, `{"status":{"allowed":false}}`), gateway.ResourceCheck{Error: noImpersonate, Version: v135}},
		"review 401":            {reviews, says(401, kubetest.Marker), gateway.ResourceCheck{Error: refusedKey, Version: v135}},
		"version refused":       {"GET /version", says(403, kubetest.Marker), gateway.ResourceCheck{OK: true}},
		"version not JSON":      {"GET /version", says(200, kubetest.Marker), gateway.ResourceCheck{OK: true}},
		"version of other type": {"GET /version", says(200, `{"gitVersion":{"a":1}}`), gateway.ResourceCheck{OK: true}},
		"version too long":      {"GET /version", says(200, `{"gitVersion":"v1.36.1"`+strings.Repeat(" ", 1<<20)+"}"), gateway.ResourceCheck{OK: true}},
		"version 401":           {"GET /version", says(401, kubetest.Marker), gateway.ResourceCheck{Error: refusedKey}},
	} {
		t.Run(name, func(t *testing.T) {
			routes := kubetest.Rights(v135, legacyRules()...)
			routes[c.route] = c.h
			require.Equal(t, c.want, newEnv(t, kubetest.Options{Routes: routes}).check(t))
		})
	}
	t.Run("constrained rules, version refused", func(t *testing.T) {
		routes := kubetest.Rights(v136, constrainedRules()...)
		routes["GET /version"] = says(403, "")
		require.Equal(t, gateway.ResourceCheck{OK: true}, newEnv(t, kubetest.Options{Routes: routes}).check(t), "no false alarm")
	})
}

// A credential the API server does not take has a clear name, and the result has no
// part of it.
func TestCheckCredentialRefused(t *testing.T) {
	e := checkEnv(t, v135, legacyRules()...)
	require.True(t, e.check(t).OK)
	e.api.SetToken(newToken())
	require.Equal(t, gateway.ResourceCheck{Error: refusedKey}, e.check(t))
	e.session.Secret = kubeconfig(`"token":"` + newToken() + `","tokenFile":"/a"`)
	require.Equal(t, gateway.ResourceCheck{Error: "kubeconfig must embed credentials"}, e.check(t))
}

// The error of a cluster out of reach names no address, and a cluster that hangs
// ends with the time of the check.
func TestCheckNoAnswer(t *testing.T) {
	e := checkEnv(t, v135, legacyRules()...)
	e.cfg.CaPem = kubetest.NewCA(t).PEM
	require.Equal(t, gateway.ResourceCheck{Error: noAnswer + ": its certificate is not trusted"}, e.check(t))

	in := gateway.ResourceCheckInput{Primary: e.session.Secret, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("dial tcp 10.9.8.7:6443: refused")
	}}
	require.Equal(t, gateway.ResourceCheck{Error: noAnswer}, kubeproxy.New().CheckResource(t.Context(), resource(t, e.cfg), in))

	routes := kubetest.Rights(v135, legacyRules()...)
	routes[reviews] = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	e = newEnv(t, kubetest.Options{Routes: routes})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	res := kubeproxy.New().CheckResource(ctx, resource(t, e.cfg), gateway.ResourceCheckInput{Primary: e.session.Secret, Dial: e.session.Dial})
	require.Equal(t, gateway.ResourceCheck{Error: noAnswer + ": no answer in time", Version: v135}, res)
}

// A check that runs out of time says so, whatever its connections end with, and
// nothing of rights: also in the many questions about groups.
func TestCheckOutOfTime(t *testing.T) {
	routes := kubetest.Rights(v135, legacyRules("devs")...)
	answer := routes[reviews]
	routes[reviews] = func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), `"name":"ops"`) {
			<-r.Context().Done()
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(b)))
		answer(w, r)
	}
	e := newEnv(t, kubetest.Options{Routes: routes})
	late := func(dial func(context.Context, string, string) (net.Conn, error)) gateway.ResourceCheck {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		return kubeproxy.New().CheckResource(ctx, resource(t, e.cfg), gateway.ResourceCheckInput{Primary: e.session.Secret, Dial: dial})
	}
	require.Equal(t, gateway.ResourceCheck{Error: noAnswer + ": no answer in time", Version: v135}, late(e.session.Dial))
	require.Equal(t, gateway.ResourceCheck{Error: noAnswer + ": no answer in time"}, late(func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, errors.New("closed")
	}))
}

// An API server that emulates an older version behaves as that one, and shows its
// own.
func TestCheckEmulatedVersion(t *testing.T) {
	const v = "v1.37.1"
	for name, c := range map[string]struct {
		emulation string
		rules     []kubetest.Rule
		want      gateway.ResourceCheck
	}{
		"1.35, constrained":      {`,"emulationMajor":"1","emulationMinor":"35"`, constrainedRules(), gateway.ResourceCheck{Error: noImpersonate, Version: v}},
		"1.35, legacy":           {`,"emulationMajor":"1","emulationMinor":"35"`, legacyRules(), gateway.ResourceCheck{OK: true, Version: v}},
		"1.36, constrained":      {`,"emulationMajor":"1","emulationMinor":"36+"`, constrainedRules(), gateway.ResourceCheck{OK: true, Version: v}},
		"1.36, legacy":           {`,"emulationMajor":"1","emulationMinor":"36"`, legacyRules(), gateway.ResourceCheck{OK: true, Version: v, Warnings: []string{"legacy_impersonation"}}},
		"none, constrained":      {``, constrainedRules(), gateway.ResourceCheck{OK: true, Version: v}},
		"one field, legacy":      {`,"emulationMinor":"35"`, legacyRules(), gateway.ResourceCheck{OK: true, Version: v, Warnings: []string{"legacy_impersonation"}}},
		"no number, constrained": {`,"emulationMajor":"a","emulationMinor":"b"`, constrainedRules(), gateway.ResourceCheck{OK: true, Version: v}},
	} {
		t.Run(name, func(t *testing.T) {
			routes := kubetest.Rights(v, c.rules...)
			routes["GET /version"] = says(200, `{"gitVersion":"`+v+`"`+c.emulation+`}`)
			require.Equal(t, c.want, newEnv(t, kubetest.Options{Routes: routes}).check(t))
		})
	}
}

var (
	ruleKey   = regexp.MustCompile(`^(?:  - |    )(apiGroups|resources|resourceNames|verbs|nonResourceURLs):(.*)$`)
	ruleValue = regexp.MustCompile(`"([^"]*)"`)
)

// chartRules are the rules of the ClusterRole of the chart in one variant, read as
// text, for a gateway that serves the groups devs and ops.
func chartRules(t *testing.T, constrained bool) []kubetest.Rule {
	t.Helper()
	b, err := os.ReadFile("../../../deploy/helm/werbot-gateway/templates/rbac.yaml")
	require.NoError(t, err)
	_, text, ok := strings.Cut(string(b), "\nrules:\n{{- if $constrained }}\n")
	require.True(t, ok)
	first, text, ok := strings.Cut(text, "\n{{- else }}\n")
	require.True(t, ok)
	second, text, ok := strings.Cut(text, "\n{{- end }}\n")
	require.True(t, ok)
	common, _, ok := strings.Cut(text, "\n---\n")
	require.True(t, ok)
	if !constrained {
		first = second
	}
	text = strings.NewReplacer(`{{ . | toString | quote }}`, `"devs" "ops"`,
		`{{ printf "impersonate-on:user-info:%s" . | quote }}`, `"impersonate-on:user-info:get"`).Replace(first + "\n" + common)
	var out []kubetest.Rule
	var into *[]string
	for l := range strings.Lines(text) {
		l = strings.TrimSuffix(l, "\n")
		if strings.HasPrefix(l, "  - ") {
			out = append(out, kubetest.Rule{})
		}
		if m := ruleKey.FindStringSubmatch(l); m != nil {
			r := &out[len(out)-1]
			into = map[string]*[]string{"apiGroups": &r.Groups, "resources": &r.Resources, "resourceNames": &r.Names, "verbs": &r.Verbs, "nonResourceURLs": &r.Paths}[m[1]]
			l = m[2]
		}
		for _, v := range ruleValue.FindAllStringSubmatch(l, -1) {
			*into = append(*into, v[1])
		}
	}
	return out
}

// The chart grants what the check asks for, and the check misses each right the
// chart grants, but for those that are no fault: the approval extra is not sent yet,
// and the check only warns without the rules on users and on what they may act on.
func TestCheckMatchesChartRules(t *testing.T) {
	good := []string{"userextras/werbot.io/approval", "users", "*"}
	for version, constrained := range map[string]bool{v135: false, v136: true} {
		rules := chartRules(t, constrained)
		require.GreaterOrEqual(t, len(rules), 4)
		require.Equal(t, gateway.ResourceCheck{OK: true, Version: version}, checkEnv(t, version, rules...).check(t))
		for i, r := range rules {
			if r.Paths != nil {
				require.False(t, checkEnv(t, version, slices.Delete(slices.Clone(rules), i, i+1)...).check(t).OK)
			}
			for j, res := range r.Resources {
				less := slices.Clone(rules)
				less[i].Resources = slices.Delete(slices.Clone(r.Resources), j, j+1)
				got := checkEnv(t, version, less...).check(t)
				require.Equal(t, slices.Contains(good, res), got.OK, res)
				require.Equal(t, res == "users", slices.Contains(got.Warnings, "users_unconfirmed"), res)
				require.Equal(t, res == "*", slices.Contains(got.Warnings, "requests_unconfirmed"), res)
			}
		}
	}
}
