package redis

import (
	"bytes"
	"slices"
	"strings"
)

var masked = []byte("[masked]")

// MaskArgs returns args with secret values replaced by [masked]: the
// arguments of AUTH, the two after AUTH in HELLO, the one after AUTH and the
// two after AUTH2 anywhere in MIGRATE, ACL SETUSER rules starting with >,
// <, # or ! and selectors holding one of these,
// and CONFIG SET values of parameters whose name contains "pass" or "auth"
// (any case). It never modifies args; when nothing is masked it returns args
// itself, else a new slice sharing the other arguments. Callers must not
// modify the result's byte slices.
func MaskArgs(args [][]byte) [][]byte {
	if len(args) < 2 {
		return args
	}
	m := masker{args: args}
	switch name := args[0]; {
	case eqFold(name, "AUTH"):
		m.from(1)
	case eqFold(name, "HELLO"):
		m.hello()
	case eqFold(name, "MIGRATE"):
		m.migrate()
	case eqFold(name, "ACL") && eqFold(args[1], "SETUSER"):
		m.aclRules()
	case eqFold(name, "CONFIG") && eqFold(args[1], "SET"):
		m.configValues()
	}
	if m.out == nil {
		return args
	}
	return m.out
}

type masker struct{ args, out [][]byte }

func (m *masker) mask(i int) {
	if i >= len(m.args) {
		return
	}
	if m.out == nil {
		m.out = slices.Clone(m.args)
	}
	m.out[i] = masked
}

func (m *masker) from(i int) {
	for ; i < len(m.args); i++ {
		m.mask(i)
	}
}

// hello follows the HELLO options after the protocol version; an option it
// does not know masks the rest (Redis refuses such a HELLO anyway).
func (m *masker) hello() {
	for i := 2; i < len(m.args); {
		switch a := m.args[i]; {
		case eqFold(a, "AUTH"):
			m.mask(i + 1)
			m.mask(i + 2)
			i += 3
		case eqFold(a, "SETNAME"):
			i += 2
		default:
			m.from(i)
			return
		}
	}
}

// migrate masks the argument after every AUTH token and the two after every
// AUTH2 token, scanning every argument without skipping: a token in the db
// or timeout slot, a masked value or a key may read as an option to Redis,
// so it over-masks rather than leave a password.
func (m *masker) migrate() {
	for i := 1; i < len(m.args); i++ {
		switch a := m.args[i]; {
		case eqFold(a, "AUTH"):
			m.mask(i + 1)
		case eqFold(a, "AUTH2"):
			m.mask(i + 1)
			m.mask(i + 2)
		}
	}
}

// aclRules masks password rules and selectors that hold any password-rule
// character (Redis refuses passwords in selectors, but the text is logged).
func (m *masker) aclRules() {
	for i := 3; i < len(m.args); i++ {
		a := m.args[i]
		if len(a) > 0 && (strings.IndexByte("><#!", a[0]) >= 0 || a[0] == '(' && bytes.ContainsAny(a, "><#!")) {
			m.mask(i)
		}
	}
}

func (m *masker) configValues() {
	for i := 2; i+1 < len(m.args); i += 2 {
		p := bytes.ToLower(m.args[i])
		if bytes.Contains(p, []byte("pass")) || bytes.Contains(p, []byte("auth")) {
			m.mask(i + 1)
		}
	}
}

func eqFold(a []byte, s string) bool {
	return len(a) == len(s) && strings.EqualFold(string(a), s)
}
