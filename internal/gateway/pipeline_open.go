package gateway

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/gateway/secrets"
	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

// Open checks the request in contract order and starts the session on the server.
// Any error frees the slot and, unless it is ErrNotReady, is reported as a denial
// (p.deny). A spool at SpoolMax, or one that cannot write, refuses the kinds the
// resource type records: recording is mandatory for them. A credential reference
// that does not resolve ends the started session with "error" instead: the
// error wraps secrets.ErrUnavailable or ErrNotFound. So does a credential
// issuer that fails (ErrIssue), after what the others issued is released.
// A session gate that refuses (ErrGateDenied) ends it gate_denied before
// any issuer runs. For a child (Session.Child) no issuer runs: its parent has
// the credential. Access that ended while the server recorded the session
// ends it access_revoked with ErrDenied, or ErrShellDenied when only its shell
// is refused now, before all of these. Module rules that changed meanwhile end
// it "error" with ErrNotReady (rulesHold).
func (p *Pipeline) Open(ctx context.Context, r OpenRequest) (*Session, error) {
	if r.Kind == KindHTTP && r.app == nil {
		return p.openApp(ctx, r)
	}
	if err := p.active.reserve(p.cfg.MaxSessions); err != nil {
		p.deny(ctx, r, AccessRequest{}, err)
		return nil, p.reject(err)
	}
	s, panicked := &Session{}, true
	defer func() {
		switch {
		case !panicked || s.finished.Load():
		case s.ID == uuid.Nil:
			p.active.release(s.holder)
		default:
			p.abort(s)
		}
	}()
	err := p.openSlot(ctx, r, s)
	panicked = false
	if err != nil {
		return nil, err
	}
	return s, nil
}

// openSlot is Open into s once it has a slot, which an error frees.
func (p *Pipeline) openSlot(ctx context.Context, r OpenRequest, s *Session) error {
	req, err := p.open(ctx, r, s)
	if err != nil {
		s.finished.Store(true) // the slot is free from here on, whatever the report does
		p.active.release(s.holder)
		p.deny(ctx, r, req, err)
		return p.reject(err)
	}
	err = p.stillAllowed(ctx, s.ID)
	if err == nil { // after the policy: a snapshot stores its parts before it, so none slips in between
		err = p.rulesHold(s.ID)
	}
	switch { // no denial: the end of the session tells it
	case errors.Is(err, ErrBusy), errors.Is(err, ErrNotReady):
		p.abort(s)
		return p.reject(err)
	case err != nil:
		cause, _ := errors.AsType[endCause](err) // each is one, or wraps one with a text for the client
		err = p.whyTaken(cause, r, s.ID)
		p.finish(ctx, s, string(cause))
		return err
	}
	s.ref = s.Secret.ref // kept for a refetch (Ruling C9)
	s.PodIdentity = p.cfg.podIdentity()
	s.start = startOf(s.User, r)
	if err := p.resolveOpen(ctx, s); err != nil {
		p.abort(s) // ends "error" with the failed fetch and frees the slot; no denial
		return err
	}
	if err := p.admitSession(ctx, s); err != nil { // ends gate_denied; no denial
		return err
	}
	if r.parent != nil {
		return nil
	}
	if err := p.issue(ctx, s); err != nil {
		p.abort(s) // releases what was issued, ends "error"; no denial
		return err
	}
	return nil
}

// causeOf is why the session id, not yet bound, has ended; nil: it goes on.
func (a *activeSessions) causeOf(id uuid.UUID) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id].cause // added by Open
}

// start records the session of req on the server (startErr maps a
// refusal) and refuses it when a module it requires is not here.
func (p *Pipeline) start(ctx context.Context, r OpenRequest, req AccessRequest, args startArgs) (started, error) {
	command, refusal := req.Command, startErr
	if r.parent != nil { // its command also on a type that has no action for commands
		command, refusal = r.Command, childStartErr
	}
	st, err := p.ctl.StartSession(ctx, req.User.ID, req.Resource.ID, r.ClientIP, r.Kind, r.Target, command, req.Classes, req.Paths, args)
	if err != nil {
		return started{}, refusal(err)
	}
	return st, p.requireModules(st)
}

// requireModules refuses the started session st when a module it requires
// is not initialized here or is unavailable (Runtime.Unavailable): the
// session ends module_unavailable.
func (p *Pipeline) requireModules(st started) error {
	if len(st.Required) == 0 {
		return nil
	}
	here := p.cfg.Runtime.Available(p.cfg.Modules)
	for _, m := range st.Required {
		if !slices.Contains(here, m) {
			if err := p.spool.End(st.ID, endModuleUnavailable, nil, nil); err != nil {
				p.log.Error("session: end not spooled; the server closes it as lost", "session_id", st.ID, "reason", endModuleUnavailable, "error", err)
			}
			return ErrModuleUnavailable
		}
	}
	return nil
}

// endModuleUnavailable ends a started session whose required module is not here.
const endModuleUnavailable = "module_unavailable"

// reject counts the refusal err and returns it as the user reads it (whyNotReady).
func (p *Pipeline) reject(err error) error {
	switch {
	case errors.Is(err, ErrBusy):
		p.busy.Inc()
	case errors.Is(err, ErrTooManySessions):
		p.tooMany.Inc()
	case errors.Is(err, ErrNotReady):
		p.notReady.Inc()
	case errors.Is(err, ErrSpoolMax):
		p.spoolFull.Inc()
	}
	return p.whyNotReady(err)
}

// maxFetches bounds the distinct fetches a session reports (secret_fetches max_items).
const maxFetches = 64

// sessionFetches are the credential references a session resolved, for
// end.json and the secret.fetch audit: distinct, at most maxFetches.
type sessionFetches struct {
	mu   sync.Mutex
	list []secrets.Fetch
}

// add keeps f unless it repeats one, the list is full or f has no store (a
// reference that does not parse: the audit could not name it, Ruling T7-b).
func (sf *sessionFetches) add(f secrets.Fetch) {
	if f.Store == "" {
		return
	}
	sf.mu.Lock()
	defer sf.mu.Unlock()
	if len(sf.list) < maxFetches && !slices.Contains(sf.list, f) {
		sf.list = append(sf.list, f)
	}
}

// withFetches is r with the fetches of s; a result without anything else
// is created for them. Without fetches r is returned as it is.
func withFetches(r *recorder.SessionResult, s *Session) *recorder.SessionResult {
	s.fetches.mu.Lock()
	defer s.fetches.mu.Unlock()
	if len(s.fetches.list) == 0 {
		return r
	}
	if r == nil {
		r = &recorder.SessionResult{}
	}
	r.SecretFetches = slices.Clone(s.fetches.list)
	return r
}

// resolve returns sec with the value its reference points at; a secret
// without a reference is returned as it is. The fetch of a session s joins
// its fetches, and a failure is logged once without detail (Ruling G15);
// nil s is a check without a session: neither audited nor logged here. A
// value its kind's connectors cannot parse is a missing reference (Ruling T7-a).
func (p *Pipeline) resolve(ctx context.Context, s *Session, sec Secret) (Secret, error) {
	if sec.ref == "" {
		return sec, nil
	}
	v, f, err := p.resolver.Resolve(ctx, sec.ref, func(v []byte) error { return usable(sec.Kind, v) })
	p.noteFetch(s, f, err)
	if err != nil {
		return Secret{}, err
	}
	return Secret{Kind: sec.Kind, Value: v, Username: sec.Username}, nil
}

// fetchResult is the result label of a failed fetch.
func fetchResult(err error) string {
	if errors.Is(err, sdksecrets.ErrNotFound) {
		return "not_found"
	}
	return "unavailable"
}

// probeCredential is GetProbeCredential of the control plane the pipeline
// has at the call, its reference unresolved: a check resolves its
// credentials together (resolveAll).
func (p *Pipeline) probeCredential(ctx context.Context, resourceID uuid.UUID, configVersion int64, slot string) (Secret, int64, error) {
	return p.ctl.GetProbeCredential(ctx, resourceID, configVersion, slot)
}

// resolveAll is secs with their references resolved in one ResolveAll,
// each value checked for its kind; failed is the index of the first secret
// whose reference failed (-1: none). No session: neither audited nor
// logged here (Ruling G11).
func (p *Pipeline) resolveAll(ctx context.Context, secs []Secret) (out []Secret, failed int, err error) {
	var refs []string
	var at []int // the index in secs of each ref
	for i, sec := range secs {
		if sec.ref != "" {
			refs, at = append(refs, sec.ref), append(at, i)
		}
	}
	out = slices.Clone(secs)
	if len(refs) == 0 {
		return out, -1, nil
	}
	vals, fs, err := p.resolver.ResolveAll(ctx, refs, func(j int, v []byte) error { return usable(secs[at[j]].Kind, v) })
	if err != nil {
		for j, f := range fs {
			if f.Error != "" {
				return nil, at[j], err
			}
		}
		return nil, at[0], err
	}
	for j, i := range at {
		out[i] = Secret{Kind: secs[i].Kind, Value: vals[j], Username: secs[i].Username}
	}
	return out, -1, nil
}

// snapshotApplied gives the resolver the secret stores, Licenses the grants
// and the Runtime the module parts of a snapshot that compiled, before its
// Policy, so a session opened next sees them. Then it closes the agents' warm
// sessions opened on other module parts (closeOnNewParts), so none of them
// serves a call the new Policy allows. The tunnel calls it on its stream
// goroutine only.
func (p *Pipeline) snapshotApplied(s *gatewayv1.Snapshot) {
	p.resolver.Update(s.GetSecretStores())
	p.cfg.Licenses.Set(s.GetLicense())
	p.cfg.Runtime.applyParts(s)
	p.active.closeOnNewParts(p.cfg.Runtime.newPartsSum())
}

// moduleSnapshotTimeout bounds the module callbacks of one snapshot.
const moduleSnapshotTimeout = 5 * time.Second

// modulesApplied runs the module callbacks of a snapshot whose Policy is
// stored (after snapshotApplied, so with its grants and parts); they share a
// deadline of moduleSnapshotTimeout. The tunnel calls it on its stream
// goroutine only.
func (p *Pipeline) modulesApplied(s *gatewayv1.Snapshot) {
	ctx, cancel := context.WithTimeout(p.stop, moduleSnapshotTimeout)
	defer cancel()
	p.cfg.Runtime.runCallbacks(ctx, s)
}
