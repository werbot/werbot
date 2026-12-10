package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/metrics"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// IssueTimeout bounds one Issue; ReleaseTimeout all the releases of a
// session, below the drain timeout (drain waits for Run, releases included).
const (
	IssueTimeout   = 10 * time.Second
	ReleaseTimeout = 15 * time.Second
)

// ErrIssue is a credential issuer that failed: the session is refused.
var ErrIssue = errors.New("dynamic credential failed")

// Issuer is a module's credential issuer (sdk.CredentialIssuer) as the
// pipeline calls it; the module host gates Applies on the feature's grant.
type Issuer struct {
	Feature string
	Types   []string // the resource types it serves
	Applies func(r sdkgw.Resource) bool
	Issue   func(ctx context.Context, s sdkgw.Session, admin sdkgw.Secret) (sdkgw.Secret, func(ctx context.Context) error, error)
}

// issued is the release of a credential an issuer gave a session.
type issued struct {
	feature string
	release func(ctx context.Context) error
}

// AddIssuer adds i after the issuers added before it; a nil Runtime ignores it.
func (rt *Runtime) AddIssuer(i Issuer) {
	if rt == nil {
		return
	}
	i.Types = slices.Clone(i.Types)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var all []Issuer
	if cur := rt.issuers.Load(); cur != nil {
		all = slices.Clone(*cur)
	}
	all = append(all, i)
	rt.issuers.Store(&all)
}

// issuersOf is the issuers in the order added; nil without any.
func (rt *Runtime) issuersOf() []Issuer {
	if rt == nil {
		return nil
	}
	if all := rt.issuers.Load(); all != nil {
		return *all
	}
	return nil
}

// issue runs the issuers of s's resource type that apply, in order: each
// replaces s.Secret with the credential it issued, which is never
// refetched, and its release joins s.issued (finish calls them). The admin
// slot of StartSession is resolved once the first issuer applies, then
// dropped. A failure is ErrIssue; the caller aborts s, which releases what
// was issued. Without an issuer for the type nothing is converted or
// allocated.
func (p *Pipeline) issue(ctx context.Context, s *Session) error {
	admin := s.admin
	s.admin = nil
	var resolved *Secret // admin, resolved once an issuer applies
	for _, is := range p.cfg.Runtime.issuersOf() {
		if !slices.Contains(is.Types, s.Resource.Type) {
			continue
		}
		var err error
		if resolved, err = p.issueWith(ctx, s, is, admin, resolved); err != nil {
			p.issueErrors(is.Feature, "issue").Inc()
			text := s.redact(err.Error())
			if resolved != nil {
				text = resolved.Redact(text)
			}
			p.log.Warn("session: credential issue failed", "session_id", s.ID, "feature", is.Feature, "error", text)
			return fmt.Errorf("%w: %s", ErrIssue, text)
		}
	}
	return nil
}

// issueWith asks is for s's credential when it applies (a panic is an
// error) and returns the admin slot it resolved on the way.
func (p *Pipeline) issueWith(ctx context.Context, s *Session, is Issuer, admin, resolved *Secret) (_ *Secret, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("issuer panicked: %v", r)
		}
	}()
	if !is.Applies(p.sdkResource(s.Resource)) {
		return resolved, nil
	}
	if resolved == nil {
		a := Secret{}
		if admin != nil {
			if a, err = p.resolve(ctx, s, *admin); err != nil {
				return nil, fmt.Errorf("admin credential: %w", err)
			}
		}
		resolved = &a
	}
	ictx, cancel := context.WithTimeout(ctx, IssueTimeout)
	defer cancel()
	start := time.Now()
	sec, release, err := is.Issue(ictx, p.sdkSession(s), sdkSecret(*resolved))
	p.cfg.Metrics.Histogram("werbot_gateway_credential_issue_seconds", "Time a credential issuer took, by feature.", issueBuckets,
		"feature", is.Feature).Observe(time.Since(start).Seconds())
	if err != nil {
		return resolved, err
	}
	if release != nil {
		s.issued = append(s.issued, issued{feature: is.Feature, release: release})
	}
	if s.prior.Kind == "" { // the first replacement: the resource's own credential stays masked
		s.prior = s.Secret
	}
	s.Secret, s.ref = Secret{Kind: sec.Kind, Value: bytes.Clone(sec.Value), Username: sec.Username}, ""
	return resolved, nil
}

// issueBuckets are the buckets of werbot_gateway_credential_issue_seconds.
var issueBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1}

// release calls the releases of s's issued credentials once, last first,
// under one ReleaseTimeout the session's end does not cancel. A failure or
// a panic is counted and logged without its text: a module's error may
// carry a credential.
func (p *Pipeline) release(ctx context.Context, s *Session) {
	if len(s.issued) == 0 {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ReleaseTimeout)
	defer cancel()
	for _, is := range slices.Backward(s.issued) {
		if err := callRelease(rctx, is.release); err != nil {
			p.issueErrors(is.feature, "release").Inc()
			p.log.Error("session: credential release failed", "session_id", s.ID, "feature", is.feature)
		}
	}
}

// callRelease runs release; a panic is an error.
func callRelease(ctx context.Context, release func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("release panicked")
		}
	}()
	return release(ctx)
}

func (p *Pipeline) issueErrors(feature, op string) *metrics.Counter {
	return p.cfg.Metrics.Counter("werbot_gateway_credential_errors_total", "Credential issuer failures, by feature and op (issue, release).",
		"feature", feature, "op", op)
}

// sdkSession is a copy of s for an issuer: Resource.MaxDuration is the
// session's limit (the gateway's when the resource sets none).
func (p *Pipeline) sdkSession(s *Session) sdkgw.Session {
	out := p.gateSession(s)
	out.Secret = sdkSecret(s.Secret)
	return out
}

// sdkResource is a copy of r for a module; Category and Kinds are those of
// its type.
func (p *Pipeline) sdkResource(r Resource) sdkgw.Resource {
	_, maxDur := limits(r, p.cfg)
	typ, _ := connector.Lookup(r.Type)
	kinds := make([]string, len(typ.Kinds))
	for i, k := range typ.Kinds {
		kinds[i] = string(k)
	}
	return sdkgw.Resource{ID: r.ID, Name: r.Name, Type: r.Type, Config: bytes.Clone(r.Config), MaxDuration: maxDur,
		Category: string(typ.Category), Kinds: kinds}
}

func sdkSecret(s Secret) sdkgw.Secret {
	return sdkgw.Secret{Kind: s.Kind, Value: bytes.Clone(s.Value), Username: s.Username}
}
