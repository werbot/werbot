// Package sitequery turns a request to a "site" resource into its operation
// text and the text into one risk class, by the path rules of the
// application preset. Anything it does not understand is opaque.
//
// The operation text is
//
//	<METHOD> <path>[?<query>][ query!<raw>][ websocket][ body:<field>=<value> | body:<field>!]
//
// with the query sorted by key, "query!<raw>", the whole query escaped, for a
// query that does not parse and
// "body:<field>!" for a body field a rule needs that was not read.
package sitequery

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Request is what the operation text of an HTTP request is built from.
type Request struct {
	Method    string
	Path      string // canonical and decoded
	RawQuery  string
	WebSocket bool
	BodyField string // the field BodyField asked for, "" is none
	BodyValue string
	// BodyParsed reports that BodyValue is the field's value in the body.
	BodyParsed bool
}

// escape keeps a method or a path one word of one line that reads as it is:
// "%", "?", spaces, bytes that are not UTF-8 and characters that do not print
// are percent-encoded.
func escape(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && n == 1 || !unicode.IsPrint(r) || strings.ContainsRune("% ?", r) {
			for _, c := range []byte(s[:n]) {
				fmt.Fprintf(&b, "%%%02X", c)
			}
		} else {
			b.WriteString(s[:n])
		}
		s = s[n:]
	}
	return b.String()
}

// Text is the operation text of r.
func Text(r Request) string {
	var b strings.Builder
	b.WriteString(escape(r.Method))
	b.WriteByte(' ')
	b.WriteString(escape(r.Path))
	switch q, err := url.ParseQuery(r.RawQuery); {
	case err != nil:
		b.WriteString(" query!" + url.QueryEscape(r.RawQuery))
	case len(q) > 0:
		b.WriteString("?" + q.Encode())
	}
	if r.WebSocket {
		b.WriteString(" websocket")
	}
	switch {
	case r.BodyField == "":
	case r.BodyParsed:
		b.WriteString(" body:" + r.BodyField + "=" + url.QueryEscape(r.BodyValue))
	default:
		b.WriteString(" body:" + r.BodyField + "!")
	}
	return b.String()
}

// ApprovalText is what an approval of the operation text covers: the text
// and, for a request with a body, the hash of the body.
func ApprovalText(text string, body []byte) string {
	if len(body) == 0 {
		return text
	}
	sum := sha256.Sum256(body)
	return text + "\nbody sha256: " + hex.EncodeToString(sum[:])
}
