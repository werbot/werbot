package identity

import (
	"context"
	"crypto/rand"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/identity/dbq"
)

// signupLogin derives the login of a user an IdP provisions from the local
// part of email, or from all of a hint without "@" (users.login CHECK
// ^[a-z0-9][a-z0-9_-]{1,31}$): lowercased, other characters as "-", leading
// non-alphanumerics dropped, cut to 28 (room for a "-N" suffix); shorter
// than 2 gives "user".
func signupLogin(email string) string {
	local := email
	if at := strings.LastIndexByte(email, '@'); at >= 0 {
		local = email[:at]
	}
	local = strings.ToLower(local)
	login := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, local)
	login = strings.TrimLeft(login, "_-")
	if len(login) > 28 {
		login = login[:28]
	}
	if len(login) < 2 {
		return "user"
	}
	return login
}

// maxLoginSuffix is the last of the "-2", "-3", … that uniqueLogin tries.
const maxLoginSuffix = 5

// uniqueLogin is base, or base with the first free suffix: "-2" to "-5", then random ones
// (randomLogin), so that it ends however many people have the login base. A reserved
// login counts as taken.
func uniqueLogin(ctx context.Context, st *dbq.Queries, base string) (string, error) {
	login := base
	for n := 2; ; n++ {
		if !reservedLogin(login) {
			taken, err := st.LoginTaken(ctx, login)
			if err != nil || !taken {
				return login, err
			}
		}
		if login = base + "-" + strconv.Itoa(n); n > maxLoginSuffix {
			login = randomLogin(base)
		}
	}
}

// randomLogin is base with a random suffix of 6 characters, at most 32 in all (the CHECK).
func randomLogin(base string) string {
	return base[:min(len(base), 25)] + "-" + strings.ToLower(rand.Text()[:6])
}
