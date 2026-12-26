package identity

import (
	"context"
	"fmt"
	"net/mail"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// createUserTries is how many logins CreateUserTx tries while others take them.
const createUserTries = 3

// CreateUserTx creates the account of a person who proved the mailbox of email: with a
// login made from it, no membership and no right over the installation. A taken email is
// ErrAlreadyExists, and tx, which runs as werbot_system, stays usable. The caller decides
// who may have an account (emailTrust is not asked) and audits. No queue is taken
// (queue.go): nobody knows the account before tx ends.
func (s *Service) CreateUserTx(ctx context.Context, tx pgx.Tx, email, name, password string) (uuid.UUID, error) {
	user, err := newUser(ctx, email, name, password)
	if err != nil {
		return uuid.Nil, err
	}
	base := signupLogin(user.Email)
	if user.Login, err = uniqueLogin(ctx, newStore(tx), base); err != nil {
		return uuid.Nil, err
	}
	id, err := insertUser(ctx, tx, user)
	for try := 1; try < createUserTries && violatedIndex(err) == "users_login_key"; try++ {
		user.Login = randomLogin(base)
		id, err = insertUser(ctx, tx, user)
	}
	if violatedIndex(err) == "users_email_key" {
		return uuid.Nil, fmt.Errorf("email already in use: %w", apperr.ErrAlreadyExists)
	}
	if err != nil {
		return uuid.Nil, err
	}
	return id, markEmailVerified(ctx, tx, id, user.Email)
}

// newUser is the account to create, validated, without a login. The address is ASCII, for
// the login form takes no other; that of an IDN has punycode. The password is hashed
// before the insert, for which others with the same login wait.
func newUser(ctx context.Context, email, name, password string) (dbq.CreateUserParams, error) {
	email = normalizeEmail(email)
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || len(email) > 254 || strings.ContainsFunc(email, func(r rune) bool { return r > unicode.MaxASCII }) {
		return dbq.CreateUserParams{}, fmt.Errorf("a valid email is required: %w", apperr.ErrInvalidArgument)
	}
	if n := utf8.RuneCountInString(name); n < 1 || n > 128 {
		return dbq.CreateUserParams{}, fmt.Errorf("name must be 1 to 128 characters: %w", apperr.ErrInvalidArgument)
	}
	if err := validatePassword(password); err != nil {
		return dbq.CreateUserParams{}, err
	}
	hash, err := hashPassword(ctx, password)
	return dbq.CreateUserParams{Email: email, Name: name, PasswordHash: hash}, err
}

// insertUser is CreateUser in a savepoint of tx: a unique violation keeps tx usable.
func insertUser(ctx context.Context, tx pgx.Tx, user dbq.CreateUserParams) (id uuid.UUID, err error) {
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) (err error) { //nolint:forbidigo // savepoint on the caller's tx, not a pool
		id, err = newStore(sp).CreateUser(ctx, user)
		return err
	})
	return id, err
}
