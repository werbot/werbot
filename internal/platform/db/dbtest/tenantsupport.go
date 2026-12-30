package dbtest

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NewSupport inserts an instance admin with a confirmed TOTP factor who is a member
// of no organization, and a pending request of this person for one hour as an admin
// of tn. The name of the person has that of tn in it.
func NewSupport(t testing.TB, pool *pgxpool.Pool, tn Tenant) (requester, request uuid.UUID) {
	t.Helper()
	if err := asSystem(pool, func(tx pgx.Tx) error {
		b := &builder{tx: tx, name: "Support of " + tn.Name}
		h := strings.ReplaceAll(uuid.NewString(), "-", "")
		b.id(&requester, `INSERT INTO users (email, login, name, password_hash, instance_admin)
			VALUES ($1, $2, $3, 'x', true) RETURNING id`, h+"@support.example.test", h, b.name)
		b.exec("INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", requester)
		b.id(&request, `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
			SELECT $1, id, name, email, 'A session does not start', 'admin', '1 hour', now() + interval '12 hours' FROM users WHERE id = $2
			RETURNING id`, tn.ID, requester)
		return b.err
	}); err != nil {
		t.Fatalf("dbtest: support of %s: %v", tn.Name, err)
	}
	return requester, request
}

// AskSupport inserts a new pending request like request, whose access has ended, by the
// same person.
func AskSupport(t testing.TB, pool *pgxpool.Pool, request uuid.UUID) uuid.UUID {
	t.Helper()
	return insertID(t, pool, `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
		SELECT org_id, requested_by, requester_name, requester_email, reason, role, duration, now() + interval '12 hours'
		FROM support_access_request WHERE id = $1 RETURNING id`, request)
}

// GrantSupport starts the access that request asks for: the request is active and
// its requester a temporary member until it expires.
func GrantSupport(t testing.TB, pool *pgxpool.Pool, request uuid.UUID) {
	t.Helper()
	if err := asSystem(pool, func(tx pgx.Tx) error {
		var user uuid.UUID
		return tx.QueryRow(context.Background(), `WITH r AS (UPDATE support_access_request
				SET status = 'active', decided_at = now(), started_at = now(), expires_at = now() + duration
				WHERE id = $1 AND status = 'pending' RETURNING *)
			INSERT INTO membership (org_id, user_id, role, expires_at, support_request_id)
			SELECT org_id, requested_by, role, expires_at, id FROM r RETURNING user_id`, request).Scan(&user)
	}); err != nil {
		t.Fatalf("dbtest: grant support: %v", err)
	}
}

// SupportBy makes user an instance admin who has access to a new organization, for one
// hour.
func SupportBy(t testing.TB, pool *pgxpool.Pool, user uuid.UUID) (request uuid.UUID) {
	t.Helper()
	org := Org(t, pool)
	if err := asSystem(pool, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `WITH u AS (UPDATE users SET instance_admin = true WHERE id = $2 RETURNING id)
			INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
			SELECT $1, id, 'Support', '', 'A session does not start', 'admin', '1 hour', now() + interval '12 hours' FROM u RETURNING id`, org, user).Scan(&request)
	}); err != nil {
		t.Fatalf("dbtest: support by %s: %v", user, err)
	}
	GrantSupport(t, pool, request)
	return request
}

// SupportState is what the temporary membership of request says: "open", or why the
// access is over.
func SupportState(t testing.TB, pool *pgxpool.Pool, request uuid.UUID) (state string) {
	t.Helper()
	if err := asSystem(pool, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT CASE WHEN disabled_at IS NULL AND expires_at > now() THEN 'open'
			WHEN disabled_at IS NOT NULL AND expires_at <= now() THEN disabled_reason ELSE 'in between' END
			FROM membership WHERE support_request_id = $1`, request).Scan(&state)
	}); err != nil {
		t.Fatalf("dbtest: state of support: %v", err)
	}
	return state
}

// EndSupport ends the access of request: the membership is gone, the request stays.
func EndSupport(t testing.TB, pool *pgxpool.Pool, request uuid.UUID) {
	t.Helper()
	if err := asSystem(pool, func(tx pgx.Tx) error {
		var id uuid.UUID
		return tx.QueryRow(context.Background(), `WITH m AS (DELETE FROM membership WHERE support_request_id = $1)
			UPDATE support_access_request SET status = 'ended', expires_at = least(expires_at, now())
			WHERE id = $1 AND status = 'active' RETURNING id`, request).Scan(&id)
	}); err != nil {
		t.Fatalf("dbtest: end support: %v", err)
	}
}
