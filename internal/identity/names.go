package identity

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// maxName is the length limit of the name of a person and of an organization, in characters.
const maxName = 128

// checkName refuses what cannot be the name of a person or an organization, which what
// says: it goes into letters to people who do not know either. Where a source gives
// organizations their plans, anybody may sign up, so there a name has no web address.
func (s *Service) checkName(what, name string) error {
	switch n := utf8.RuneCountInString(name); {
	case strings.ContainsFunc(name, isInvisible):
		return fmt.Errorf("%s contains invisible characters: %w", what, apperr.ErrInvalidArgument)
	case n > maxName || !strings.ContainsFunc(name, isVisible):
		return fmt.Errorf("%s must be 1 to %d characters and not blank: %w", what, maxName, apperr.ErrInvalidArgument)
	case s.cfg.PlanLimits.HasSource() && hasWebAddress(name):
		return fmt.Errorf("%s contains a web address: %w", what, apperr.ErrInvalidArgument)
	}
	return nil
}

// isInvisible reports whether r shows nothing in a name, breaks its line or turns its
// direction. Persian, Indian languages and emoji need the two joiners.
func isInvisible(r rune) bool {
	const nonJoiner, joiner = '\u200c', '\u200d'
	return r != nonJoiner && r != joiner &&
		unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point)
}

// isVisible reports whether r alone makes a name.
func isVisible(r rune) bool { return unicode.IsGraphic(r) && !unicode.IsSpace(r) && !unicode.IsMark(r) }

// providerName is the name an identity provider gives a new account, without the characters
// that checkName refuses; login when nothing is left of it or it is too long.
func providerName(name, login string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if isInvisible(r) {
			return -1
		}
		return r
	}, name))
	if utf8.RuneCountInString(name) > maxName || !strings.ContainsFunc(name, isVisible) {
		return login
	}
	return name
}

// plainDots gives name the dots of a domain and takes away the joiners, which a reader does not see.
var plainDots = strings.NewReplacer("\u3002", ".", "\uff0e", ".", "\uff61", ".", "\u200c", "", "\u200d", "")

// hasWebAddress reports whether a mail program may make a link of a part of name: "://",
// "www." or a domain name under a known public suffix.
func hasWebAddress(name string) bool {
	name = strings.ToLower(plainDots.Replace(name))
	if strings.Contains(name, "://") || strings.Contains(name, "www.") {
		return true
	}
	for word := range strings.FieldsFuncSeq(name, func(r rune) bool {
		return r != '.' && r != '-' && !unicode.In(r, unicode.L, unicode.M, unicode.N)
	}) {
		if isDomain(strings.Trim(word, ".-")) {
			return true
		}
	}
	return false
}

// isDomain reports whether word is a name under a suffix of the public suffix list.
func isDomain(word string) bool {
	if ascii, err := idna.Lookup.ToASCII(word); err == nil {
		word = ascii
	}
	suffix, icann := publicsuffix.PublicSuffix(word)
	return suffix != word && (icann || strings.Contains(suffix, ".")) // a suffix without either is unknown to the list
}
