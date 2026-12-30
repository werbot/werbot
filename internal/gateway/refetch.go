package gateway

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/werbot/werbot/internal/gateway/mask"
)

// ErrTargetAuth marks a connector error where the target refused the
// session's credential at login; LoginWithRefetch retries on it. The user
// never reads it: the connector's own text stands.
var ErrTargetAuth = errors.New("target rejected credentials")

// errAlreadyRefetched refuses a second refetch in one session (Ruling G2).
var errAlreadyRefetched = errors.New("credential already refetched")

// LoginWithRefetch runs login with the session's credential. When the target
// refuses it (ErrTargetAuth) and the session can refetch
// (SessionHooks.RefreshCredential), it logs in once more with a new value;
// a refetch error or the same value returns the first error without a
// second login. The second refusal is returned as it is.
func LoginWithRefetch(ctx context.Context, s *Session, login func(Secret) error) error {
	err := login(s.Secret)
	refresh := HooksFrom(ctx).RefreshCredential
	if !errors.Is(err, ErrTargetAuth) || refresh == nil {
		return err
	}
	sec, rerr := refresh(ctx)
	if rerr != nil || bytes.Equal(sec.Value, s.Secret.Value) {
		return err
	}
	s.prior, s.Secret = s.Secret, sec
	return login(sec)
}

// maskValues are the values output masking hides: the session's credential
// and the one a refetch replaced (Ruling C10).
func (s *Session) maskValues() [][]byte { return append(s.Secret.Values(), s.prior.Values()...) }

// redact is text bound for the log without the session's credential nor the
// one a refetch replaced, the longest value first (Ruling C10).
func (s *Session) redact(text string) string { return s.redactFrom(text, 0) }

// redactSent is text bound for the server (querylog lines, approvals, the
// session result, console denials) without the session's credential values
// of at least mask.MinSecretLen bytes, as output masking: a shorter value
// would garble ordinary text that approvers read.
func (s *Session) redactSent(text string) string { return s.redactFrom(text, mask.MinSecretLen) }

// redactSentAll is redactSent of each of texts as a new slice; nil stays nil.
func (s *Session) redactSentAll(texts []string) []string {
	if texts == nil {
		return nil
	}
	out := make([]string, len(texts))
	for i, t := range texts {
		out[i] = s.redactSent(t)
	}
	return out
}

// redactFrom is text without the session's credential values of at least
// minLen bytes, the longest value first.
func (s *Session) redactFrom(text string, minLen int) string {
	return redact(text, s.Secret.Kind, s.valuesFrom(minLen))
}

// valuesFrom are the maskValues of at least minLen bytes, the longest first.
func (s *Session) valuesFrom(minLen int) [][]byte {
	vs := slices.DeleteFunc(s.maskValues(), func(v []byte) bool { return len(v) < minLen })
	slices.SortFunc(vs, func(a, b []byte) int { return cmp.Compare(len(b), len(a)) })
	return vs
}

// refreshCredential is SessionHooks.RefreshCredential of s: one refetch of
// the reference its credential came from, the server's RPC for an mcp
// session without one (stage 22), else nil (Ruling C9).
func (p *Pipeline) refreshCredential(s *Session) func(ctx context.Context) (Secret, error) {
	switch {
	case s.ref != "":
		return func(ctx context.Context) (Secret, error) { return p.refetch(ctx, s) }
	case s.Resource.Type == "mcp":
		return func(ctx context.Context) (Secret, error) { return p.ctl.RefreshCredential(ctx, s.ID) }
	}
	return nil
}

// refetch reads the reference of s again after the target refused its
// value, once per session; the fetch joins the session's fetches.
func (p *Pipeline) refetch(ctx context.Context, s *Session) (Secret, error) {
	if s.refetched.Swap(true) {
		return Secret{}, errAlreadyRefetched
	}
	kind := s.Secret.Kind
	v, f, err := p.resolver.Refetch(ctx, s.ref, s.Secret.Value, func(v []byte) error { return usable(kind, v) })
	s.fetches.add(f)
	if err != nil {
		p.log.Warn("session: credential refetch failed", "session_id", s.ID, "store", f.Store, "mount", f.Mount, "path", f.Path,
			"result", fetchResult(err))
		return Secret{}, err
	}
	return Secret{Kind: kind, Value: v, Username: s.Secret.Username}, nil
}
