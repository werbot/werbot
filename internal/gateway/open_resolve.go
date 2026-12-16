package gateway

import (
	"context"
	"slices"

	"github.com/werbot/werbot/internal/gateway/secrets"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// resolveOpen resolves the credential reference of the session s Open
// started. When an issuer applies and the admin slot is a reference too,
// the two are read in one ResolveEach, so the references of one store take
// one FetchBatch (Ruling T34): s.admin then holds the admin value, or
// s.adminErr its failure, which issue reports as a failed admin read always
// did. The primary is read even then: an issuer may hand it back (an agent
// without agent roles keeps the resource's credential). A failed primary
// is the error, as a single read's. A session a gate decides keeps the old
// order (Ruling T34-b): the admin slot, the most privileged credential, is
// read at issue only after the gates admitted the session.
func (p *Pipeline) resolveOpen(ctx context.Context, s *Session) error {
	if s.gates != nil || s.Secret.ref == "" || s.admin == nil || s.admin.ref == "" || !p.issuerApplies(s) {
		sec, err := p.resolve(ctx, s, s.Secret)
		s.Secret = sec
		return err
	}
	secs := []Secret{s.Secret, *s.admin}
	refs := []string{secs[0].ref, secs[1].ref}
	vals, fs, errs := p.resolver.ResolveEach(ctx, refs, func(i int, v []byte) error { return usable(secs[i].Kind, v) })
	for i, f := range fs {
		p.noteFetch(s, f, errs[i])
	}
	if errs[0] != nil {
		clear(vals[1])
		s.Secret = Secret{}
		return errs[0]
	}
	s.Secret = Secret{Kind: secs[0].Kind, Value: vals[0], Username: secs[0].Username}
	if errs[1] != nil {
		s.adminErr = errs[1]
		return nil
	}
	s.admin = &Secret{Kind: secs[1].Kind, Value: vals[1], Username: secs[1].Username}
	return nil
}

// noteFetch joins the fetch f of the session s (nil: a check without a
// session, neither audited nor logged) to its fetches and logs a failure
// once without detail (Ruling G15).
func (p *Pipeline) noteFetch(s *Session, f secrets.Fetch, err error) {
	if s == nil {
		return
	}
	s.fetches.add(f)
	if err != nil {
		p.log.Warn("session: credential reference failed", "session_id", s.ID, "store", f.Store, "mount", f.Mount, "path", f.Path,
			"result", fetchResult(err))
	}
}

// issuerApplies reports whether an issuer of s's resource type applies to
// it now; a panicking Applies counts as not (issue asks it again and
// refuses the session then).
func (p *Pipeline) issuerApplies(s *Session) bool {
	r := p.sdkResource(s.Resource)
	return slices.ContainsFunc(p.cfg.Runtime.issuersOf(), func(is Issuer) bool {
		return slices.Contains(is.Types, s.Resource.Type) && issuerAppliesTo(is, r)
	})
}

func issuerAppliesTo(is Issuer, r sdkgw.Resource) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return is.Applies(r)
}

// adminSecret is the admin slot admin resolved for an issuer: empty
// without one, the failure resolveOpen kept, else its value (a reference
// is read now).
func (p *Pipeline) adminSecret(ctx context.Context, s *Session, admin *Secret) (Secret, error) {
	switch {
	case admin == nil:
		return Secret{}, nil
	case s.adminErr != nil:
		return Secret{}, s.adminErr
	}
	return p.resolve(ctx, s, *admin)
}
