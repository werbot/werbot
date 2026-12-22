package kubeproxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"golang.org/x/sync/errgroup"
)

const (
	maxAnswer = 64 << 10 // of an answer to the check
	// checkParallel is how many questions of one check are open at a time.
	// ponytail: a role that names its groups takes one question a group and variant.
	// 2048 groups, the most a resource maps, need 256 rounds: above about 115 ms an
	// answer (half of it where both variants are asked) they do not fit the 30 s of a
	// check, which then ends with "no answer in time". More at a time would help.
	checkParallel = 8
)

// errReview is an answer to a review that is none. What the cluster said is not in
// it.
var errReview = errors.New("the cluster did not say what the gateway may do (docs/kubernetes.md#rbac)")

// right is a permission the check asks for: verb on a resource, or on a path of
// the API server.
type right struct{ verb, group, resource, subresource, name, path string }

// version is the gitVersion of the API server, and the version it behaves as, which
// is another one while it emulates that. Both are empty when it does not tell, which
// is no fault: the gateway needs no right to read it.
func (c *Cluster) version(ctx context.Context) (shown, behaves string, err error) {
	var v struct{ GitVersion, EmulationMajor, EmulationMinor string }
	ok, err := c.ask(ctx, http.MethodGet, "version", nil, &v)
	switch {
	case !ok:
		return "", "", err
	case v.EmulationMajor != "" && v.EmulationMinor != "":
		return v.GitVersion, "v" + v.EmulationMajor + "." + v.EmulationMinor, nil
	}
	return v.GitVersion, v.GitVersion, nil
}

// missing are the names of groups g does not allow. A rule without names allows
// all, so that one question is enough.
func (c *Cluster) missing(ctx context.Context, g right, groups []string) ([]string, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	all, err := c.may(ctx, []right{g})
	if err != nil || all[0] {
		return nil, err
	}
	asked := make([]right, len(groups))
	for i, name := range groups {
		asked[i] = g
		asked[i].name = name
	}
	has, err := c.may(ctx, asked)
	if err != nil {
		return nil, err
	}
	var out []string
	for i, name := range groups {
		if !has[i] {
			out = append(out, name)
		}
	}
	return out, nil
}

// may reports for each right whether the gateway's account has it.
func (c *Cluster) may(ctx context.Context, rights []right) ([]bool, error) {
	out := make([]bool, len(rights))
	var g errgroup.Group // no context of its own: a connection with a canceled request does not close at once
	g.SetLimit(checkParallel)
	for i, r := range rights {
		g.Go(func() error {
			var review struct{ Status struct{ Allowed bool } }
			ok, err := c.ask(ctx, http.MethodPost, "apis/authorization.k8s.io/v1/selfsubjectaccessreviews", r.review(), &review)
			out[i] = review.Status.Allowed
			if err == nil && !ok {
				return errReview
			}
			return err
		})
	}
	return out, g.Wait()
}

// review is the SelfSubjectAccessReview that asks for r.
func (r right) review() []byte {
	spec := map[string]any{"resourceAttributes": map[string]string{
		"verb": r.verb, "group": r.group, "resource": r.resource, "subresource": r.subresource, "name": r.name}}
	if r.path != "" {
		spec = map[string]any{"nonResourceAttributes": map[string]string{"verb": r.verb, "path": r.path}}
	}
	b, _ := json.Marshal(map[string]any{"apiVersion": "authorization.k8s.io/v1", "kind": "SelfSubjectAccessReview", "spec": spec}) // strings only
	return b
}

// ask sends body to path as the gateway itself and reads the answer into out; false
// for one that is no success, too long or not understood.
func (c *Cluster) ask(ctx context.Context, method, path string, body []byte, out any) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.host.JoinPath(path).String(), bytes.NewReader(body)) //nolint:gosec // path is one of the two above
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.RoundTrip(req) // no client: a redirect is an answer
	if err != nil {
		return false, err
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err = cmp.Or(err, res.Body.Close()); err != nil {
		return false, err
	}
	return res.StatusCode/100 == 2 && json.Unmarshal(b, out) == nil, nil
}
