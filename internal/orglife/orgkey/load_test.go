package orgkey_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// calls are the ways to use the key of an organization; reads never make one.
func calls(k *orgkey.Keys, v sealed) (reads, writes map[string]func(context.Context, uuid.UUID) error) {
	reads = map[string]func(context.Context, uuid.UUID) error{
		"Open": func(ctx context.Context, org uuid.UUID) error {
			plain, err := k.Open(ctx, org, v.ct, v.keyID)
			return noValue(err, plain == nil)
		},
		"OpenAEAD": func(ctx context.Context, org uuid.UUID) error {
			a, keyID, err := k.OpenAEAD(ctx, org, orgkey.PurposeRecording, org)
			return noValue(err, a == nil && keyID == "")
		},
	}
	writes = map[string]func(context.Context, uuid.UUID) error{
		"Seal": func(ctx context.Context, org uuid.UUID) error {
			ct, keyID, err := k.Seal(ctx, org, []byte("plain text"))
			return noValue(err, ct == nil && keyID == "")
		},
		"AEAD": func(ctx context.Context, org uuid.UUID) error {
			a, keyID, err := k.AEAD(ctx, org, orgkey.PurposeRecording, org)
			return noValue(err, a == nil && keyID == "")
		},
	}
	return reads, writes
}

var errValueWithError = errors.New("test: an error came with a value")

func noValue(err error, empty bool) error {
	if err != nil && !empty {
		return errValueWithError
	}
	return err
}

// assertNoSecret checks that text shows secret in no usual form.
func assertNoSecret(t *testing.T, text string, secret []byte) {
	t.Helper()
	for _, form := range []string{string(secret), hex.EncodeToString(secret), base64.StdEncoding.EncodeToString(secret),
		fmt.Sprintf("%d", secret), fmt.Sprintf("%#v", secret), fmt.Sprintf("%q", secret)} {
		assert.NotContains(t, text, form)
	}
}

// TestKeysNoKeyFailsClosed: reading makes no key, and a stored key that cannot
// be used is an error for readers and writers alike: no value, no new key, no
// change of the row, nothing of the key in the text. B works as before.
func TestKeysNoKeyFailsClosed(t *testing.T) {
	r := newRig(t)
	first := r.replica(t, r.box)
	value, ofB := seal(t, first, r.a, "pw"), seal(t, first, r.b, "pw of B")
	secret, rowB := r.secret(t, r.box, r.a), r.row(t, r.b)
	wrap := func(box *secretbox.Box, plain ...byte) []any {
		ct, keyID, err := box.Seal(plain)
		require.NoError(t, err)
		return []any{ct, keyID}
	}
	const set = "UPDATE org_key SET wrapped = $2, wrap_key_id = $3 WHERE org_id = $1"

	for name, tc := range map[string]struct {
		sql    string
		args   []any
		is     error
		exists bool
	}{
		"missing": {sql: "DELETE FROM org_key WHERE org_id = $1", is: orgkey.ErrNoKey},
		"changed": {sql: "UPDATE org_key SET wrapped = set_byte(wrapped, 20, get_byte(wrapped, 20) # 1) WHERE org_id = $1", exists: true},
		"empty":   {sql: "UPDATE org_key SET wrapped = '' WHERE org_id = $1", exists: true},
		"key of B": {sql: "UPDATE org_key k SET wrapped = b.wrapped, wrap_key_id = b.wrap_key_id FROM org_key b WHERE k.org_id = $1 AND b.org_id = $2",
			args: []any{r.b}, exists: true},
		"unknown installation key": {sql: set, args: wrap(newBox(t, 7), append(r.a[:], secret...)...), is: secretbox.ErrUnknownKey, exists: true},
		"without organization":     {sql: set, args: wrap(r.box, secret...), exists: true},
		"too short":                {sql: set, args: wrap(r.box, append(r.a[:], secret[:31]...)...), exists: true},
		"too long":                 {sql: set, args: wrap(r.box, append(r.a[:], append(secret[:32:32], 0)...)...), exists: true},
	} {
		t.Run(name, func(t *testing.T) {
			var wrapped []byte
			var wrapKeyID string
			require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT wrapped, wrap_key_id FROM org_key WHERE org_id = $1", r.a).Scan(&wrapped, &wrapKeyID))
			defer r.exec(t, `INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, $2, $3)
				ON CONFLICT (org_id) DO UPDATE SET wrapped = $2, wrap_key_id = $3`, r.a, wrapped, wrapKeyID)
			opens(t, r.replica(t, r.box), r.a, value, "pw") // control: this row works
			r.exec(t, tc.sql, append([]any{r.a}, tc.args...)...)
			before := r.row(t, r.a)
			require.Equal(t, tc.exists, before != "")

			k := r.replica(t, r.box)
			reads, writes := calls(k, value)
			try := reads
			if tc.exists {
				for call, fn := range writes {
					try[call] = fn
				}
			}
			for call, fn := range try {
				for range 2 { // the first failure leaves nothing behind that lets the second pass
					err := fn(t.Context(), r.a)
					require.Error(t, err, call)
					require.NotErrorIs(t, err, errValueWithError, call)
					if tc.is != nil {
						require.ErrorIs(t, err, tc.is, call)
					} else {
						require.NotErrorIs(t, err, orgkey.ErrNoKey, call)
					}
					assertNoSecret(t, fmt.Sprintf("%v %+v %#v", err, err, err), secret)
				}
			}
			assert.Equal(t, before, r.row(t, r.a))
			opens(t, k, r.b, ofB, "pw of B")
			assert.Equal(t, rowB, r.row(t, r.b))
		})
	}
	assertNoSecret(t, fmt.Sprintf("%v %+v %#v", first, first, first), secret)
}

// TestKeysCreateIsLogged: a new key leaves one line with the organization and
// the key id, and no part of the key; using it leaves none.
func TestKeysCreateIsLogged(t *testing.T) {
	r := newRig(t)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	v := seal(t, r.replica(t, r.box), r.a, "pw")
	line := logs.String()
	assert.Contains(t, line, "organization key created")
	assert.Contains(t, line, r.a.String())
	assert.Contains(t, line, v.keyID)
	assertNoSecret(t, line, r.secret(t, r.box, r.a))
	seal(t, r.replica(t, r.box), r.a, "again") // each replica reads the key first
	opens(t, r.replica(t, r.box), r.a, v, "pw")
	assert.Equal(t, line, logs.String())
}

// TestKeysNoOrganization: without an organization, or for one that does not
// exist, nothing is sealed.
func TestKeysNoOrganization(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, r.box)
	_, _, err := k.Seal(t.Context(), uuid.Nil, []byte("x"))
	require.ErrorIs(t, err, dbx.ErrNoOrg)
	gone := uuid.New()
	ct, _, err := k.Seal(t.Context(), gone, []byte("x"))
	require.EqualError(t, err, "organization "+gone.String()+": orgkey: organization not found: not found")
	assert.Nil(t, ct)
	assert.Empty(t, r.row(t, gone))
}
