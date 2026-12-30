package identity

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// createUser is CreateUserTx in a system transaction of its own.
func createUser(ctx context.Context, svc *Service, email, name, password string) (id uuid.UUID, err error) {
	err = dbx.System(ctx, svc.pool, dbx.ReasonModule, func(tx pgx.Tx) error {
		id, err = svc.CreateUserTx(ctx, tx, email, name, password)
		return err
	})
	return id, err
}

// account is a row of users without the password.
type account struct {
	Email, Login, Name string
	Verified, Admin    bool
}

func accountOf(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) (a account) {
	t.Helper()
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT email, login, name, email_verified_at IS NOT NULL, instance_admin FROM users WHERE id = $1", id).
		Scan(&a.Email, &a.Login, &a.Name, &a.Verified, &a.Admin))
	return a
}

// TestCreateUserTx: the account has the normalized address, proven, a login of its own and
// the password; it is in no organization and manages nothing.
func TestCreateUserTx(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "B"), "bob", principal.RoleOwner)
	id, err := createUser(t.Context(), svc, " Alice@Example.COM ", "Alice", testPassword)
	require.NoError(t, err)
	assert.Equal(t, account{"alice@example.com", "alice", "Alice", true, false}, accountOf(t, pool, id))
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1", id))
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM audit_event"), "the module writes the event")
	var hash string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT password_hash FROM users WHERE id = $1", id).Scan(&hash))
	ok, err := verifyPassword(t.Context(), hash, testPassword)
	require.NoError(t, err)
	assert.True(t, ok)

	second, err := createUser(t.Context(), svc, "alice@other.io", strings.Repeat("я", 128), testPassword)
	require.NoError(t, err)
	assert.Equal(t, "alice-2", accountOf(t, pool, second).Login)
	for _, reserved := range []string{"root", "admin", "administrator"} {
		id, err := createUser(t.Context(), svc, reserved+"@example.com", "R", testPassword)
		require.NoError(t, err)
		assert.Equal(t, reserved+"-2", accountOf(t, pool, id).Login, "the login is reserved")
	}

	before := count(t, pool, "SELECT count(*) FROM users")
	for name, tc := range map[string]struct {
		email, name, password string
		want                  error
	}{
		"the address is taken":     {"ALICE@example.com", "A", testPassword, apperr.ErrAlreadyExists},
		"a short password":         {"carol@example.com", "C", "elevenchars", apperr.ErrInvalidArgument},
		"no address":               {"not-an-email", "C", testPassword, apperr.ErrInvalidArgument},
		"an address with a name":   {"Carol <carol@example.com>", "C", testPassword, apperr.ErrInvalidArgument},
		"an address in brackets":   {"<carol@example.com>", "C", testPassword, apperr.ErrInvalidArgument},
		"a local part, not ASCII":  {"jörg@example.com", "C", testPassword, apperr.ErrInvalidArgument},
		"a domain, not ASCII":      {"carol@bücher.example", "C", testPassword, apperr.ErrInvalidArgument},
		"an address that is long":  {strings.Repeat("c", 243) + "@example.com", "C", testPassword, apperr.ErrInvalidArgument},
		"no name":                  {"carol@example.com", "", testPassword, apperr.ErrInvalidArgument},
		"a name of 129 characters": {"carol@example.com", strings.Repeat("я", 129), testPassword, apperr.ErrInvalidArgument},
	} {
		_, err := createUser(t.Context(), svc, tc.email, tc.name, tc.password)
		require.ErrorIs(t, err, tc.want, name)
		assert.NotContains(t, err.Error(), tc.password, name)
	}
	assert.Equal(t, before, count(t, pool, "SELECT count(*) FROM users"))
	_, err = createUser(t.Context(), svc, strings.Repeat("c", 242)+"@example.com", "C", testPassword)
	require.NoError(t, err, "control: the longest address")
	_, err = createUser(t.Context(), svc, "carol@xn--bcher-kva.example", "C", testPassword)
	require.NoError(t, err, "control: the domain in punycode")
}

// TestCreateUserTxKeepsTx: a taken address leaves the transaction of the module usable.
func TestCreateUserTxKeepsTx(t *testing.T) {
	svc, pool, _ := newTestService(t)
	var id uuid.UUID
	require.NoError(t, dbx.System(t.Context(), svc.pool, dbx.ReasonModule, func(tx pgx.Tx) (err error) {
		id, err = svc.CreateUserTx(t.Context(), tx, "alice@example.com", "Alice", testPassword)
		require.NoError(t, err)
		_, err = svc.CreateUserTx(t.Context(), tx, "alice@example.com", "Mallory", testPassword)
		require.ErrorIs(t, err, apperr.ErrAlreadyExists)
		return nil
	}))
	assert.Equal(t, "Alice", accountOf(t, pool, id).Name)
}

// TestCreateUserManySameLocalPart: the hundredth info@ of another domain still gets an account.
func TestCreateUserManySameLocalPart(t *testing.T) {
	svc, pool, _ := newTestService(t)
	for i := range 105 {
		_, err := createUser(t.Context(), svc, fmt.Sprintf("info@%d.test", i), "Info", testPassword)
		require.NoError(t, err, i)
	}
	assert.Equal(t, 105, count(t, pool, "SELECT count(DISTINCT login) FROM users WHERE login LIKE 'info%'"))
	assert.Equal(t, 5, count(t, pool, "SELECT count(*) FROM users WHERE login IN ('info', 'info-2', 'info-3', 'info-4', 'info-5')"))
	assert.Equal(t, 100, count(t, pool, "SELECT count(*) FROM users WHERE login ~ '^info-[a-z0-9]{6}$'"))

	long := strings.Repeat("x", 28)
	for i := range 7 {
		_, err := createUser(t.Context(), svc, fmt.Sprintf("%s@%d.test", long, i), "Long", testPassword)
		require.NoError(t, err, i)
	}
	assert.Equal(t, 2, count(t, pool, "SELECT count(*) FROM users WHERE login ~ '^x{25}-[a-z0-9]{6}$'"))
}

// TestCreateUserRace: of two accounts for one address, made at the same time, one passes;
// people with the same local part all get an account.
func TestCreateUserRace(t *testing.T) {
	svc, pool, _ := newTestService(t)
	race := func(emails ...string) []error {
		errs := make([]error, len(emails))
		var wg sync.WaitGroup
		for i, email := range emails {
			wg.Go(func() { _, errs[i] = createUser(t.Context(), svc, email, "Someone", testPassword) })
		}
		wg.Wait()
		return errs
	}
	for i := range 5 {
		email := fmt.Sprintf("same@%d.test", i)
		errs := race(email, email)
		require.True(t, (errs[0] == nil) != (errs[1] == nil), "exactly one passes: %v", errs)
		for _, err := range errs {
			if err != nil {
				require.ErrorIs(t, err, apperr.ErrAlreadyExists)
			}
		}
		require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM users WHERE email = $1", email))
	}
	for i := range 3 {
		var emails []string
		for j := range 8 {
			emails = append(emails, fmt.Sprintf("info%d@%d.test", i, j))
		}
		for _, err := range race(emails...) {
			require.NoError(t, err)
		}
	}
}

// TestCreateUserLoginTakenMeanwhile: the login goes to an account that commits between the
// look for a free one and the insert.
func TestCreateUserLoginTakenMeanwhile(t *testing.T) {
	svc, pool, _ := newTestService(t)
	var id uuid.UUID
	require.NoError(t, lockedDuring(t, pool, func() (err error) {
		id, err = createUser(context.Background(), svc, "alice@other.io", "Alice", testPassword)
		return err
	}, "", lock("INSERT INTO users (email, login, name, password_hash) VALUES ('alice@example.com', 'alice', 'Alice', '')"), nothing))
	assert.Regexp(t, "^alice-[a-z0-9]{6}$", accountOf(t, pool, id).Login)
}

// TestCreateUserTxDeniedInOrgTx: in a transaction of an organization no account is made.
func TestCreateUserTxDeniedInOrgTx(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "A")
	err := dbx.InOrg(t.Context(), svc.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		_, err := svc.CreateUserTx(t.Context(), tx, "alice@example.com", "Alice", testPassword)
		return err
	})
	require.ErrorContains(t, err, "permission denied for table users")
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM users"))
	_, err = createUser(t.Context(), svc, "alice@example.com", "Alice", testPassword)
	require.NoError(t, err, "control: a system transaction")
}
