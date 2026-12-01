package sftpproxy

import (
	"context"
	"time"
)

// recheck decides the OPEN or OPENDIR of each handle r names again once the
// snapshot changed since that handle was last decided (Ruling F2): the same
// op on the same resolved paths, with no approval asked. As the sweeper lets
// a running exec go on, a deny that an approval would lift passes. A denied
// handle is revoked: this and every later request on it is refused with the
// rule's message, except CLOSE, which still reaches the target. An unchanged
// version costs no decision.
func (p *proxy) recheck(ctx context.Context, r request) error {
	if r.typ == typeClose {
		return nil
	}
	for _, hs := range r.handles {
		if err := p.recheckHandle(ctx, hs); err != nil {
			return err
		}
	}
	return nil
}

// recheckHandle rechecks the open handle hs; a handle the gateway does not
// know is the target's to refuse.
func (p *proxy) recheckHandle(ctx context.Context, hs string) error {
	version := p.g.Version()
	h, op, revoked := p.due(hs, version)
	switch {
	case revoked != "":
		return &refusal{fxPermissionDenied, revoked}
	case h == nil:
		return nil
	}
	op.Recheck = true
	v, err := p.g.Check(ctx, op)
	if err != nil {
		return err
	}
	allowed := v.Allow || len(v.Obligations) > 0
	if !allowed {
		p.g.Log(p.denied(&checked{op: op, v: v}, time.Now(), v.Message))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if allowed {
		h.version = version
		return nil
	}
	h.revoked, h.broken = v.Message, true // a revoked transfer is not complete
	return &refusal{fxPermissionDenied, v.Message}
}

// due is the open handle hs and its op when its last decision predates
// version, else nil; revoked is the message of a revoked one.
func (p *proxy) due(hs, version string) (h *handle, op Op, revoked string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch h = p.handles[hs]; {
	case h == nil:
		return nil, Op{}, ""
	case h.revoked != "":
		return nil, Op{}, h.revoked
	case h.version == version:
		return nil, Op{}, ""
	}
	return h, h.op, ""
}
