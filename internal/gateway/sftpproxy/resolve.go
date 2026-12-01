package sftpproxy

import (
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// maxPath bounds a client path and a resolved path (Ruling G5).
const maxPath = 4096

// refusal is a STATUS the gateway answers in place of the target.
type refusal struct {
	code uint32
	msg  string
}

func (r *refusal) Error() string { return r.msg }

// The gateway's refusals of a request it cannot decide.
var (
	errUnresolvable = &refusal{fxPermissionDenied, "path cannot be resolved"}
	errUnsafePath   = &refusal{fxPermissionDenied, "path cannot be resolved"} // a client path failing pathOK
	errNoParent     = &refusal{fxNoSuchFile, "No such file"}
	errBadHandle    = &refusal{fxFailure, "invalid handle"}
	errHandles      = &refusal{fxFailure, "too many open handles"}
)

// pathOK reports a path of at most maxPath bytes of valid UTF-8 without
// NUL or other control characters, bidirectional controls or line and
// paragraph separators (Ruling G5): the target reads such a path as the
// gateway does, and an approver reads it as it is.
func pathOK(p string) bool {
	return len(p) <= maxPath && utf8.ValidString(p) && !strings.ContainsFunc(p, unsafeRune)
}

// unsafeRune is a rune pathOK refuses.
func unsafeRune(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Bidi_Control, unicode.Zl, unicode.Zp)
}

// resolved is p when it can name a checked path: pathOK, absolute and
// clean; else errUnresolvable.
func resolved(p string) (string, error) {
	if !pathOK(p) || !strings.HasPrefix(p, "/") || path.Clean(p) != p {
		return "", errUnresolvable
	}
	return p, nil
}

// resolve sets op's paths to specs resolved at the target in order; a
// symlink's target comes after its link (the first ref) and is read from
// the link's directory. A second path of one spec is followed.
func (p *proxy) resolve(specs []pathSpec, op *Op) error {
	refs := make([]shellclass.PathRef, 0, len(specs))
	var followed []int
	for _, s := range specs {
		paths, err := p.specPaths(s, refs)
		if err != nil {
			return err
		}
		if len(paths) == 2 {
			followed = append(followed, len(refs)+1)
		}
		for _, at := range paths {
			refs = append(refs, shellclass.PathRef{Path: at, Access: s.access})
		}
	}
	op.Paths, op.followed = refs, followed
	return nil
}

// specPaths are the paths the target may act on for s. A path ending in
// "/" that names the entry itself is followed by the target when the entry
// is a link, so both are decided (Ruling T5-b).
func (p *proxy) specPaths(s pathSpec, refs []shellclass.PathRef) ([]string, error) {
	var at string
	var err error
	switch {
	case s.handle != "":
		at, err = p.handlePath(s.handle)
	case s.linkTarget && len(refs) > 0:
		at, err = p.resolvePath(linkTarget(refs[0].Path, s.raw), true)
	case !s.follow && strings.HasSuffix(s.raw, "/"):
		return p.entryAndTarget(s.raw)
	default:
		at, err = p.resolvePath(s.raw, s.follow)
	}
	return []string{at}, err
}

// entryAndTarget is the entry raw names and, when it differs, the path the
// target reaches following it.
func (p *proxy) entryAndTarget(raw string) ([]string, error) {
	entry, err := p.resolvePath(raw, false)
	if err != nil {
		return nil, err
	}
	target, err := p.resolvePath(raw, true)
	switch {
	case err != nil:
		return nil, err
	case target == entry:
		return []string{entry}, nil
	}
	return []string{entry, target}, nil
}

// rawRefs are the client's raw paths (or handles) of specs, quoted, for
// the deny line of an op the gateway could not resolve (Ruling T5-a).
func rawRefs(specs []pathSpec) []shellclass.PathRef {
	refs := make([]shellclass.PathRef, 0, len(specs))
	for _, s := range specs {
		refs = append(refs, shellclass.PathRef{Path: strconv.Quote(s.raw + s.handle), Access: s.access})
	}
	return refs
}

// linkTarget is the path a symlink at link (resolved) points at with
// target: absolute as given, relative from the link's directory.
func linkTarget(link, target string) string {
	if target == "" || strings.HasPrefix(target, "/") {
		return target
	}
	return strings.TrimSuffix(path.Dir(link), "/") + "/" + target
}

// resolvePath resolves a client path at the target. follow resolves a
// final symlink (REALPATH); a path the target cannot resolve that way is
// resolved by its parent and must not exist (a link the target cannot
// follow is refused). Otherwise the entry itself is its parent's REALPATH
// plus its name.
func (p *proxy) resolvePath(raw string, follow bool) (string, error) {
	if raw == "" {
		return "", errUnresolvable
	}
	if !follow {
		return p.parentJoin(raw)
	}
	at, code, err := p.realpath(raw)
	switch {
	case err != nil:
		return "", err
	case code == fxOK:
		return resolved(at)
	case code != fxNoSuchFile:
		return "", errUnresolvable
	}
	if at, err = p.parentJoin(raw); err != nil {
		return "", err
	}
	if code, err = p.lstat(at); err != nil {
		return "", err
	}
	if code != fxNoSuchFile {
		return "", errUnresolvable // the entry exists: a link the target cannot follow
	}
	return at, nil
}

// parentJoin resolves the parent of raw and appends its last name. raw is
// split at its last "/" after trailing ones, without folding "." or ".."
// (Ruling G6): the target resolves them. The parent is asked as "<dir>/.",
// so that a target resolving a missing last name lexically (OpenSSH ≥ 8)
// reports a missing parent: SSH_FX_NO_SUCH_FILE.
func (p *proxy) parentJoin(raw string) (string, error) {
	dir, base := splitRaw(raw)
	if base == "" || base == "." || base == ".." {
		return "", errUnresolvable
	}
	at, code, err := p.realpath(dir + "/.")
	switch {
	case err != nil:
		return "", err
	case code == fxNoSuchFile:
		return "", errNoParent
	case code != fxOK:
		return "", errUnresolvable
	}
	return resolved(strings.TrimSuffix(at, "/") + "/" + base)
}

// splitRaw splits raw at its last "/" after trailing ones: "a/b" is "a" and
// "b", "b" is "." and "b", "/b" is "/" and "b".
func splitRaw(raw string) (dir, base string) {
	s := strings.TrimRight(raw, "/")
	switch i := strings.LastIndexByte(s, '/'); {
	case i < 0:
		return ".", s
	case i == 0:
		return "/", s[1:]
	default:
		return s[:i], s[i+1:]
	}
}

// realpath asks the target for the canonical form of at: the name, or the
// STATUS code of a refusal. Any other reply is ErrMalformed.
func (p *proxy) realpath(at string) (string, uint32, error) {
	rp, err := p.ownCall(func(id uint32) packet { return realpathPacket(id, at) })
	switch {
	case err != nil:
		return "", 0, err
	case rp.typ == typeName && len(rp.r.names) == 1:
		return rp.r.names[0], fxOK, nil
	case rp.typ == typeStatus && rp.r.status != fxOK:
		return "", rp.r.status, nil
	}
	return "", 0, ErrMalformed
}

// lstat asks the target whether at exists, without following a link: OK
// or the STATUS code. Any other reply is ErrMalformed.
func (p *proxy) lstat(at string) (uint32, error) {
	rp, err := p.ownCall(func(id uint32) packet { return lstatPacket(id, at) })
	switch {
	case err != nil:
		return 0, err
	case rp.typ == typeAttrs:
		return fxOK, nil
	case rp.typ == typeStatus && rp.r.status != fxOK:
		return rp.r.status, nil
	}
	return 0, ErrMalformed
}

// handlePath is the path a handle was opened on.
func (p *proxy) handlePath(h string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if hd := p.handles[h]; hd != nil && len(hd.op.Paths) > 0 {
		return hd.op.Paths[0].Path, nil
	}
	return "", errBadHandle
}
