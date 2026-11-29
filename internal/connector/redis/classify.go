package redis

import (
	"bytes"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Dialect is the sqlclass dialect of Redis command texts (FormatArgs lines).
const Dialect sqlclass.Dialect = TypeName

func init() { sqlclass.Register(Dialect, Classifier{}) }

// maxKey bounds a "NAME|SUB" lookup key; longer names are not in the table.
const maxKey = 32

// classResults holds one shared Classes slice per class, so Classify does
// not allocate (sqlclass results are read-only).
var classResults = map[shellclass.Class][]shellclass.Class{
	shellclass.Read:        {shellclass.Read},
	shellclass.Write:       {shellclass.Write},
	shellclass.Destructive: {shellclass.Destructive},
	shellclass.Privilege:   {shellclass.Privilege},
	shellclass.Egress:      {shellclass.Egress},
	shellclass.Opaque:      {shellclass.Opaque},
}

// Classifier is the sqlclass parser of the Redis dialect.
type Classifier struct{}

// Classify classifies a command text by its first two arguments (name and
// subcommand) with the command table. A text that SplitArgs refuses, an
// empty text, a module command and an unknown command are opaque. Tables
// stay empty: keys are not tables.
func (Classifier) Classify(text string, _ sqlclass.Options) sqlclass.Result {
	return sqlclass.Result{Classes: classResults[classify(text)], Statements: 1}
}

func classify(text string) shellclass.Class {
	var nameBuf, subBuf [maxKey]byte
	i := skipSpace(text, 0)
	if i == len(text) {
		return shellclass.Opaque
	}
	name, i, err := scanArg(text, i, nameBuf[:0])
	if err != nil {
		return shellclass.Opaque
	}
	var sub []byte
	if i = skipSpace(text, i); i < len(text) {
		if sub, i, err = scanArg(text, i, subBuf[:0]); err != nil {
			return shellclass.Opaque
		}
	}
	if !validRest(text, i) {
		return shellclass.Opaque
	}
	return lookup(name, sub)
}

// validRest reports whether the arguments after s[i] split without error.
func validRest(s string, i int) bool {
	var scratch []byte
	for i = skipSpace(s, i); i < len(s); i = skipSpace(s, i) {
		var err error
		if scratch, i, err = scanArg(s, i, scratch[:0]); err != nil {
			return false
		}
	}
	return true
}

// lookup finds "NAME|SUB", then "NAME" (both upper-cased) in the table. A
// name with "." (module command, O4) or "|" is opaque.
func lookup(name, sub []byte) shellclass.Class {
	if len(name) > maxKey || bytes.ContainsAny(name, ".|") {
		return shellclass.Opaque
	}
	var buf [maxKey]byte
	key := appendUpper(buf[:0], name)
	if len(sub) > 0 && len(key)+1+len(sub) <= maxKey {
		if c, ok := commands[string(appendUpper(append(key, '|'), sub))]; ok {
			return c
		}
	}
	if c, ok := commands[string(key)]; ok {
		return c
	}
	return shellclass.Opaque
}

func appendUpper(dst, b []byte) []byte {
	for _, c := range b {
		if 'a' <= c && c <= 'z' {
			c -= 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}
