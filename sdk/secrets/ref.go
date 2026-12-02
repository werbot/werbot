package secrets

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	scheme       = "vault://"
	maxRef       = 1024
	maxPath      = 512
	maxKey       = 256
	maxNamespace = 256
	versionArg   = "version="
)

var (
	storeRe     = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)
	mountRe     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	namespaceRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// ValidStoreName reports a store name: ^[a-z0-9-]{1,63}$.
func ValidStoreName(name string) bool { return storeRe.MatchString(name) }

// ValidMount reports a mount: one path segment ^[A-Za-z0-9._-]{1,128}$, not . or ..
func ValidMount(m string) bool { return mountRe.MatchString(m) && m != "." && m != ".." }

// ValidNamespace reports "" (none) or at most 256 bytes of "/"-separated
// segments ^[A-Za-z0-9._-]{1,64}$, none . or ..
func ValidNamespace(ns string) bool {
	if ns == "" {
		return true
	}
	if len(ns) > maxNamespace {
		return false
	}
	for seg := range strings.SplitSeq(ns, "/") {
		if !namespaceRe.MatchString(seg) || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// ValidAddress reports an http or https URL with a host and no userinfo; a
// unix:// address would replace the dialer.
func ValidAddress(addr string) bool {
	u, err := url.Parse(addr)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// Ref points at one key of a secret: vault://<store>/<mount>/<path>#<key>[?version=N].
type Ref struct {
	Store, Mount, Path, Key string
	Version                 int // 0 means the latest version
}

// ParseRef parses a credential reference. The key is cut before the version, so
// "?" is not a URL query and net/url does not apply. Every error wraps ErrNotFound.
func ParseRef(s string) (Ref, error) {
	rest, ok := strings.CutPrefix(s, scheme)
	if !ok || len(s) > maxRef || !utf8.ValidString(s) {
		return Ref{}, invalid("reference")
	}
	head, tail, ok := strings.Cut(rest, "#")
	if !ok {
		return Ref{}, invalid("key")
	}
	parts := strings.SplitN(head, "/", 3)
	if len(parts) != 3 {
		return Ref{}, invalid("path")
	}
	r := Ref{Store: parts[0], Mount: parts[1], Path: parts[2]}
	key, version, hasVersion := strings.Cut(tail, "?")
	r.Key = key
	if err := r.check(); err != nil {
		return Ref{}, err
	}
	if hasVersion {
		n, err := parseVersion(version)
		if err != nil {
			return Ref{}, err
		}
		r.Version = n
	}
	return r, nil
}

// String returns the canonical form; ParseRef(r.String()) == r for every parsed r.
func (r Ref) String() string {
	s := scheme + r.Store + "/" + r.Mount + "/" + r.Path + "#" + r.Key
	if r.Version > 0 {
		s += "?" + versionArg + strconv.Itoa(r.Version)
	}
	return s
}

func (r Ref) check() error {
	switch {
	case !ValidStoreName(r.Store):
		return invalid("store")
	case !ValidMount(r.Mount):
		return invalid("mount")
	case !validPath(r.Path):
		return invalid("path")
	case len(r.Key) == 0 || len(r.Key) > maxKey || strings.ContainsFunc(r.Key, badKeyRune):
		return invalid("key")
	}
	return nil
}

func validPath(p string) bool {
	if len(p) > maxPath || strings.ContainsFunc(p, badPathRune) {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func badPathRune(r rune) bool { return r == '?' || unicode.IsSpace(r) || unicode.IsControl(r) }

// badKeyRune needs no '?' check: the first '?' already ends the key.
func badKeyRune(r rune) bool { return r == '#' || unicode.IsControl(r) }

// parseVersion accepts only "version=N" with N an unsigned decimal in
// 1..2147483647 without leading zeros, so String reproduces it exactly.
func parseVersion(q string) (int, error) {
	v, ok := strings.CutPrefix(q, versionArg)
	if !ok || v == "" || v[0] == '0' || strings.ContainsFunc(v, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, invalid("version")
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return 0, invalid("version")
	}
	return int(n), nil
}

func invalid(what string) error { return fmt.Errorf("%w: invalid %s", ErrNotFound, what) }
