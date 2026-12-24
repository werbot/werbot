// Package supportview decides what a person with support access reads in the
// answers that a member of the organization gets whole: not the commands of others,
// and of an address only where it is. It never applies to a regular member.
package supportview

import (
	"encoding/pem"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/principal"
)

// Hides reports whether the text of commands, queries and arguments of an object is
// hidden from p. Support reads only its own: owner is the user or the actor of the
// object, and request the support access it was made with. Both have to match, so an
// object from an earlier access of the same person is hidden too.
func Hides(p principal.Principal, owner, request *uuid.UUID) bool {
	if p.SupportRequestID == nil {
		return false
	}
	return owner == nil || *owner != p.UserID || request == nil || *request != *p.SupportRequestID
}

// Address is the scheme, host and port of a URL, or the host and port of an address
// without a scheme. A login, path, query or fragment may hold a key. What cannot be
// read as an address gives "", but a single word is a valid host and comes back as it
// is: only for fields whose writer accepts nothing but an address.
func Address(s string) string {
	if !strings.Contains(s, "://") {
		s = "//" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.TrimPrefix((&url.URL{Scheme: u.Scheme, Host: u.Host}).String(), "//")
}

// CutURL is the Address of a value that contains "://", and any other value as it is.
// A text with a URL after other words gives "", since nobody can say where the URL ends.
func CutURL(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	return Address(s)
}

// Certificates is the certificates in the PEM text s, without a key that somebody
// pasted together with them.
func Certificates(s string) string {
	var out strings.Builder
	for block, rest := pem.Decode([]byte(s)); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == "CERTIFICATE" {
			out.Write(pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes}))
		}
	}
	return out.String()
}
