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
	vaultScheme  = "vault"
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
	schemeRe    = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)
	versionIDRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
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

// Ref points at a secret. A vault reference has Scheme "" and the form
// vault://<store>/<mount>/<path>#<key>[?version=N]; a reference of another
// registered scheme has the form <scheme>://<store>/<path>[#<key>][?version=<id>].
type Ref struct {
	Store, Mount, Path, Key string
	Version                 int    // vault only: 0 means the latest version
	Scheme                  string // "" for vault
	VersionID               string // other schemes only: "" means the current version
}

// Pinned reports a reference to one fixed version.
func (r Ref) Pinned() bool { return r.Version > 0 || r.VersionID != "" }

// ParseRef parses a credential reference: vault:// always, another scheme
// only when a Describer registered it. In both grammars the key comes before
// the version, so "?" is not a URL query and net/url does not apply. Every
// error wraps ErrNotFound.
func ParseRef(s string) (Ref, error) {
	name, rest, ok := strings.Cut(s, "://")
	if !ok || len(s) > maxRef || !utf8.ValidString(s) || !schemeRe.MatchString(name) {
		return Ref{}, invalid("reference")
	}
	if name == vaultScheme {
		return parseVault(rest)
	}
	if _, ok := LookupScheme(name); !ok {
		return Ref{}, invalid("scheme")
	}
	return parseScheme(name, rest)
}

func parseVault(rest string) (Ref, error) {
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

// parseScheme parses <store>/<path>[#<key>][?version=<id>]: neither the path
// nor the key holds "?", so the first "?" starts the version.
func parseScheme(name, rest string) (Ref, error) {
	body, version, hasVersion := strings.Cut(rest, "?")
	head, key, hasKey := strings.Cut(body, "#")
	store, path, _ := strings.Cut(head, "/")
	r := Ref{Scheme: name, Store: store, Path: path, Key: key}
	switch {
	case !ValidStoreName(store):
		return Ref{}, invalid("store")
	case !validPath(path):
		return Ref{}, invalid("path")
	case hasKey && !validKey(key):
		return Ref{}, invalid("key")
	}
	if hasVersion {
		id, ok := strings.CutPrefix(version, versionArg)
		if !ok || !versionIDRe.MatchString(id) {
			return Ref{}, invalid("version")
		}
		r.VersionID = id
	}
	return r, nil
}

// String returns the canonical form; ParseRef(r.String()) == r for every parsed r.
func (r Ref) String() string {
	if r.Scheme == "" {
		s := vaultScheme + "://" + r.Store + "/" + r.Mount + "/" + r.Path + "#" + r.Key
		if r.Version > 0 {
			s += "?" + versionArg + strconv.Itoa(r.Version)
		}
		return s
	}
	s := r.Scheme + "://" + r.Store + "/" + r.Path
	if r.Key != "" {
		s += "#" + r.Key
	}
	if r.VersionID != "" {
		s += "?" + versionArg + r.VersionID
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
	case !validKey(r.Key):
		return invalid("key")
	}
	return nil
}

func validKey(k string) bool {
	return len(k) > 0 && len(k) <= maxKey && !strings.ContainsFunc(k, badKeyRune)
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
