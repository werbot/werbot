package identity

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/argon2"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// argon2id parameters (contract §3.1): time=3, memory=64 MiB, threads=2, 32-byte key, 16-byte salt.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16
)

var errMalformedHash = errors.New("identity: malformed password hash")

// dummyHash is verified when no user matches the email, so an unknown email
// costs the same argon2 work as a wrong password.
var dummyHash = encodeHash(make([]byte, argonSaltLen), make([]byte, argonKeyLen))

// argonSlots bounds concurrent argon2 runs: each allocates its memory
// parameter (64 MiB), so public Login cannot exhaust the process memory.
// ponytail: per-process cap of GOMAXPROCS runs (~GOMAXPROCS × 64 MiB); callers
// queue on it. Login is also rate limited per IP and email (ratelimit.go).
var argonSlots = make(chan struct{}, runtime.GOMAXPROCS(0))

// argonKey is argon2.IDKey run in a free slot; it gives up with ctx.Err()
// when ctx ends first.
func argonKey(ctx context.Context, pw, salt []byte, time, memory uint32, threads uint8, keyLen uint32) ([]byte, error) {
	select {
	case argonSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-argonSlots }()
	return argon2.IDKey(pw, salt, time, memory, threads, keyLen), nil
}

// hashPassword returns pw as an argon2id PHC string.
func hashPassword(ctx context.Context, pw string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := argonKey(ctx, []byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	if err != nil {
		return "", err
	}
	return encodeHash(salt, key), nil
}

func encodeHash(salt, key []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

// verifyPassword reports whether pw matches the PHC string encoded, using the
// parameters stored in it.
func verifyPassword(ctx context.Context, encoded, pw string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return false, errMalformedHash
	}
	var memory, time uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &time, &threads); err != nil {
		return false, errMalformedHash
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, errMalformedHash
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) == 0 {
		return false, errMalformedHash
	}
	got, err := argonKey(ctx, []byte(pw), salt, time, memory, threads, uint32(len(key))) //nolint:gosec // key length comes from our own 32-byte hashes
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, key) == 1, nil
}

var errWrongPassword = fmt.Errorf("current password is wrong: %w", apperr.ErrInvalidArgument)

// checkCurrentPassword verifies a password the user re-enters to confirm a
// change: a mismatch is errWrongPassword, a user without a password
// (created by an IdP) is ErrFailedPrecondition.
func checkCurrentPassword(ctx context.Context, hash, pw string) error {
	if hash == "" {
		return fmt.Errorf("the account has no password, sign in with the identity provider: %w", apperr.ErrFailedPrecondition)
	}
	ok, err := verifyPassword(ctx, hash, pw)
	if err != nil {
		return err
	}
	if !ok {
		return errWrongPassword
	}
	return nil
}

// credentials are the email and password hash of a user as an operation read
// them when it checked the password.
type credentials = dbq.GetCredentialsRow

// lockPassword locks the user for a change of the account (LockUser) that the
// password of was allows, then calls recheckPassword.
func lockPassword(ctx context.Context, st *dbq.Queries, userID uuid.UUID, was credentials, wrong error) error {
	if err := st.LockUser(ctx, userID); err != nil {
		return err
	}
	return recheckPassword(ctx, st, userID, was, wrong)
}

// recheckPassword returns wrong unless userID still has the email and password
// hash of was: a reset or a change may have committed since the caller checked
// the password. The caller's transaction holds the user's row, at least FOR
// SHARE, so a new password or email that comes later waits and ends what it opens.
func recheckPassword(ctx context.Context, st *dbq.Queries, userID uuid.UUID, was credentials, wrong error) error {
	now, err := st.GetCredentials(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && now != was {
		return wrong
	}
	return err
}

// inviteePassword checks password against hash: a user without a password
// (IdP-provisioned) answers errInvalidCredentials at the same cost, as Login.
func inviteePassword(ctx context.Context, hash, password string) error {
	ok, err := verifyPassword(ctx, cmp.Or(hash, dummyHash), password)
	if err == nil && (!ok || hash == "") {
		err = errInvalidCredentials
	}
	return err
}

// loginPattern is the users.login CHECK (migrations/00003_users.sql).
var loginPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,31}$`)

// reservedLogin reports whether no new user may take login: applications receive
// the login, and these names are their local superusers. Users who already have
// one keep it.
func reservedLogin(login string) bool {
	return login == "admin" || login == "administrator" || login == "root"
}

// validateLogin checks login against the users.login CHECK and reservedLogin.
func validateLogin(login string) error {
	if !loginPattern.MatchString(login) {
		return fmt.Errorf("login must match %s: %w", loginPattern, apperr.ErrInvalidArgument)
	}
	if reservedLogin(login) {
		return fmt.Errorf("login %q is reserved, choose another: %w", login, apperr.ErrInvalidArgument)
	}
	return nil
}

// validatePassword enforces the 12–256 character rule.
func validatePassword(pw string) error {
	if n := utf8.RuneCountInString(pw); n < 12 || n > 256 {
		return fmt.Errorf("password must be 12 to 256 characters: %w", apperr.ErrInvalidArgument)
	}
	return nil
}
