package supportaccess

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// readable reports whether a reader sees text as it is: UTF-8 without control and
// invisible characters and without those that change its direction. Line breaks and
// tabs may stay. A text that is not empty has something to see.
func readable(text string) bool {
	hidden := func(r rune) bool {
		return !unicode.IsGraphic(r) && !strings.ContainsRune("\n\r\t", r) ||
			r == '\u2800' || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) // letters and a sign without a picture
	}
	shows := func(r rune) bool { return unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S) }
	return utf8.ValidString(text) && !strings.ContainsFunc(text, hidden) && (text == "" || strings.ContainsFunc(text, shows))
}

// shownName is what the organization reads as the name of u, also after the account is
// gone: the name with the login, which tells two people of one name apart, or only the
// login. That is so for a name that says nothing, that cannot be read, that could show
// another login beside the real one, or that has an address: addresses of staff do not
// stay in the organization. A login has neither an @ nor brackets.
func shownName(u dbq.LockRequesterRow) string {
	name := strings.TrimSpace(u.Name)
	if name == "" || strings.EqualFold(name, u.Login) || !readable(name) || strings.ContainsAny(name, "\n\r\t()（）@＠") {
		return u.Login
	}
	return name + " (" + u.Login + ")"
}
