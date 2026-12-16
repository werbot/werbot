package secrets

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/werbot/werbot/sdk/secrets"
)

// target is a parsed reference with its store and the store kind's provider.
type target struct {
	ref secrets.Ref
	st  secrets.Store
	p   secrets.Provider
	f   Fetch
}

// target finds what s points at, refusing before any provider call: a
// reference that does not parse or names no store is not found; a store of a
// kind (or a reference of a scheme) this gateway has no provider for is
// unavailable; a scheme other than the kind's is not found; a licensed kind
// without an Enforce grant is unavailable (an expired licence still reads).
func (r *Resolver) target(s string) (target, error) {
	ref, err := secrets.ParseRef(s)
	if err != nil {
		return r.unparsed(s, err)
	}
	t := target{ref: ref, f: Fetch{Store: ref.Store, Mount: ref.Mount, Path: ref.Path, Version: ref.Version, VersionID: ref.VersionID}}
	if t.st, t.p, err = r.provider(ref.Store, secrets.ErrNotFound); err != nil {
		if errors.Is(err, secrets.ErrUnavailable) {
			r.log.Warn("secrets: secret store kind " + t.st.Kind + " is not supported by this gateway")
		}
		return t, err
	}
	d, described := t.p.(secrets.Describer)
	if schemeOf(d, described) != cmp.Or(ref.Scheme, vaultScheme) {
		return t, fmt.Errorf("%w: reference scheme does not match the store kind", secrets.ErrNotFound)
	}
	return t, r.licensed(t.st, t.p)
}

// licensed refuses a store of a licensed kind without an Enforce grant
// before any provider call (an expired licence still reads).
func (r *Resolver) licensed(st secrets.Store, p secrets.Provider) error {
	if d, ok := p.(secrets.Describer); ok && d.Feature() != "" && !r.license(d.Feature()).Enforce {
		r.log.Warn("secrets: feature not licensed", "kind", st.Kind, "feature", string(d.Feature()))
		return fmt.Errorf("%w: feature not licensed", secrets.ErrUnavailable)
	}
	return nil
}

// vaultScheme is the scheme of a Ref with Scheme "" and of every provider
// without Describer (P3 providers read vault:// references).
const vaultScheme = "vault"

func schemeOf(d secrets.Describer, described bool) string {
	if described {
		return d.Scheme()
	}
	return vaultScheme
}

// unparsed refuses a reference that does not parse. One of a scheme this
// gateway does not know, naming a store of the snapshot, is unavailable:
// the gateway lacks the store's kind, the reference may be right.
func (r *Resolver) unparsed(s string, err error) (target, error) {
	scheme, rest, ok := strings.Cut(s, "://")
	if !ok || scheme == vaultScheme {
		return target{}, err
	}
	if _, known := secrets.LookupScheme(scheme); known {
		return target{}, err
	}
	name, _, _ := strings.Cut(rest, "/")
	r.mu.RLock()
	st, found := r.stores[name]
	r.mu.RUnlock()
	if !found {
		return target{}, err
	}
	r.log.Warn("secrets: secret store kind " + st.Kind + " is not supported by this gateway")
	return target{f: Fetch{Store: name}}, fmt.Errorf("%w: reference scheme not supported by this gateway", secrets.ErrUnavailable)
}

// Resolve reads the value ref points at within FetchTimeout. A value check
// refuses (nil: none) is not found; the check's error text is never passed
// on. The error wraps secrets.ErrUnavailable or secrets.ErrNotFound. Fetch
// describes the attempt for the audit, also on error.
func (r *Resolver) Resolve(ctx context.Context, ref string, check func([]byte) error) ([]byte, Fetch, error) {
	vals, fs, err := r.ResolveAll(ctx, []string{ref}, func(_ int, v []byte) error {
		if check == nil {
			return nil
		}
		return check(v)
	})
	if err != nil {
		return nil, fs[0], err
	}
	return vals[0], fs[0], nil
}

// ResolveAll reads the values refs point at, one Fetch per ref in order. The
// refs of one store whose provider is a BatchFetcher go in one FetchBatch;
// other refs are fetched one by one, each call within FetchTimeout. check
// (nil: none) refuses value i like Resolve's check. On an error, the first
// in order, no value is returned.
func (r *Resolver) ResolveAll(ctx context.Context, refs []string, check func(i int, v []byte) error) ([][]byte, []Fetch, error) {
	vals, fs, errs := r.ResolveEach(ctx, refs, check)
	for _, err := range errs {
		if err != nil {
			for _, v := range vals {
				clear(v)
			}
			return nil, fs, err
		}
	}
	return vals, fs, nil
}

// ResolveEach reads refs as ResolveAll does and returns the result of each:
// value i, or nil and its error (which wraps secrets.ErrUnavailable or
// secrets.ErrNotFound).
func (r *Resolver) ResolveEach(ctx context.Context, refs []string, check func(i int, v []byte) error) ([][]byte, []Fetch, []error) {
	targets := make([]target, len(refs))
	errs := make([]error, len(refs))
	var stores []string // in order of first use
	groups := map[string][]int{}
	for i, s := range refs {
		targets[i], errs[i] = r.target(s)
		if errs[i] != nil {
			continue
		}
		name := targets[i].st.Name
		if _, ok := groups[name]; !ok {
			stores = append(stores, name)
		}
		groups[name] = append(groups[name], i)
	}
	vals := make([][]byte, len(refs))
	for _, name := range stores {
		r.fetchGroup(ctx, targets, groups[name], vals, errs)
	}
	return r.finish(refs, targets, vals, errs, check)
}

// fetchGroup reads the refs idx of one store into vals and errs.
func (r *Resolver) fetchGroup(ctx context.Context, targets []target, idx []int, vals [][]byte, errs []error) {
	t := targets[idx[0]]
	defer r.settle(t.st)
	if b, ok := t.p.(secrets.BatchFetcher); ok && len(idx) > 1 {
		refs := make([]secrets.Ref, len(idx))
		for j, i := range idx {
			refs[j] = targets[i].ref
		}
		for j, res := range r.batch(ctx, b, t.st, refs) {
			vals[idx[j]], errs[idx[j]] = res.Value, res.Err
		}
		return
	}
	for _, i := range idx {
		cctx, cancel := context.WithTimeout(ctx, secrets.FetchTimeout)
		vals[i], errs[i] = t.p.Fetch(cctx, t.st, targets[i].ref, r.auth)
		cancel()
	}
}

// batch reads refs in one FetchBatch within FetchTimeout; an answer of
// another length is unavailable for every ref.
func (r *Resolver) batch(ctx context.Context, b secrets.BatchFetcher, st secrets.Store, refs []secrets.Ref) []secrets.Result {
	ctx, cancel := context.WithTimeout(ctx, secrets.FetchTimeout)
	defer cancel()
	res := b.FetchBatch(ctx, st, refs, r.auth)
	if len(res) == len(refs) {
		return res
	}
	for _, x := range res {
		clear(x.Value)
	}
	res = make([]secrets.Result, len(refs))
	for j := range res {
		res[j].Err = fmt.Errorf("%w: batch answered another number of references", secrets.ErrUnavailable)
	}
	return res
}

// finish checks every value, counts and describes every fetch, and returns
// the values and errors, a failed value cleared and nil.
func (r *Resolver) finish(refs []string, targets []target, vals [][]byte, errs []error, check func(int, []byte) error) ([][]byte, []Fetch, []error) {
	fs := make([]Fetch, len(refs))
	for i := range refs {
		if errs[i] == nil {
			errs[i] = accept(vals[i], func(v []byte) error { return checkOf(check, i, v) })
		}
		fs[i] = targets[i].f
		if errs[i] != nil {
			clear(vals[i])
			vals[i] = nil
			fs[i].Error, errs[i] = r.count(errs[i])
			continue
		}
		r.ok.Inc()
	}
	return vals, fs, errs
}

func checkOf(check func(int, []byte) error, i int, v []byte) error {
	if check == nil {
		return nil
	}
	return check(i, v)
}

// count counts a failed fetch and returns its refusal text and its error,
// never one of unknown content.
func (r *Resolver) count(err error) (string, error) {
	if errors.Is(err, secrets.ErrNotFound) {
		r.absent.Inc()
	} else {
		r.unavail.Inc()
	}
	return refusal(err), sanitize(err)
}

// refusal is the text of err's sentinel: not found, else unavailable.
func refusal(err error) string {
	if errors.Is(err, secrets.ErrNotFound) {
		return secrets.ErrNotFound.Error()
	}
	return secrets.ErrUnavailable.Error()
}

// sanitize is err when it wraps a refusal sentinel, else ErrUnavailable.
func sanitize(err error) error {
	if errors.Is(err, secrets.ErrNotFound) || errors.Is(err, secrets.ErrUnavailable) {
		return err
	}
	return secrets.ErrUnavailable // never pass on an error of unknown content
}

// accept refuses an empty value, one over maxValue and one check refuses
// (nil: none) as not found, clearing it; the check's text is never passed on.
func accept(v []byte, check func([]byte) error) error {
	if len(v) == 0 || len(v) > maxValue {
		clear(v)
		return fmt.Errorf("%w: value is empty or over %d bytes", secrets.ErrNotFound, maxValue)
	}
	if check != nil && check(v) != nil {
		clear(v)
		return fmt.Errorf("%w: value refused by its check", secrets.ErrNotFound)
	}
	return nil
}
