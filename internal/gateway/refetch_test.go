package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/secrets"
	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

// LoginWithRefetch logs in again only after a target refusal, once, and only
// with a value other than the refused one.
func TestLoginWithRefetch(t *testing.T) {
	errNet := errors.New("network down")
	for _, tc := range []struct {
		name     string
		first    error // the first login's error
		second   error // the second login's error
		refresh  func() (Secret, error)
		logins   int
		value    string // the session's value after the call
		wantErr  error
		refetchd bool // RefreshCredential was asked
	}{
		{name: "ok", logins: 1, value: "old"},
		{name: "refused then new", first: ErrTargetAuth, refresh: newValue("new"), logins: 2, value: "new", refetchd: true},
		{name: "same value", first: ErrTargetAuth, refresh: newValue("old"), logins: 1, value: "old", wantErr: ErrTargetAuth, refetchd: true},
		{name: "refresh error", first: ErrTargetAuth, refresh: func() (Secret, error) { return Secret{}, errNet },
			logins: 1, value: "old", wantErr: ErrTargetAuth, refetchd: true},
		{name: "no refresh", first: ErrTargetAuth, logins: 1, value: "old", wantErr: ErrTargetAuth},
		{name: "other error", first: errNet, refresh: newValue("new"), logins: 1, value: "old", wantErr: errNet},
		{name: "refused twice", first: ErrTargetAuth, second: fmt.Errorf("%w: second", ErrTargetAuth), refresh: newValue("new"),
			logins: 2, value: "new", wantErr: ErrTargetAuth, refetchd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Session{Secret: Secret{Kind: "password", Value: []byte("old")}}
			var h SessionHooks
			asked := false
			if tc.refresh != nil {
				h.RefreshCredential = func(context.Context) (Secret, error) { asked = true; return tc.refresh() }
			}
			var seen []string
			err := LoginWithRefetch(WithHooks(t.Context(), h), s, func(sec Secret) error {
				seen = append(seen, string(sec.Value))
				if len(seen) == 1 {
					return tc.first
				}
				return tc.second
			})
			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr == nil {
				require.NoError(t, err)
			}
			assert.Len(t, seen, tc.logins)
			assert.Equal(t, tc.value, string(s.Secret.Value))
			assert.Equal(t, tc.refetchd, asked)
			if tc.name == "refused twice" {
				assert.ErrorContains(t, err, "second", "the second refusal is returned")
			}
		})
	}
}

func newValue(v string) func() (Secret, error) {
	return func() (Secret, error) { return Secret{Kind: "password", Value: []byte(v)}, nil }
}

// A session from a reference refetches once: a second RefreshCredential
// fails without a store call; both fetches reach end.json, the second
// marked refetch.
func TestRefetchOncePerSession(t *testing.T) {
	e, store, _ := newRefEnv(t)
	s := e.open(t, "fake", KindExec)
	refresh := e.p.hooks(s).RefreshCredential
	require.NotNil(t, refresh)
	sec, err := refresh(t.Context())
	require.NoError(t, err)
	assert.Equal(t, valueMarker, string(sec.Value))
	_, err = e.p.hooks(s).RefreshCredential(t.Context()) // new hooks: still the same session
	require.ErrorContains(t, err, "credential already refetched")
	fetches, _ := store.counts()
	assert.Equal(t, 2, fetches, "one fetch at open, one refetch")
	e.p.abort(s)
	assert.Equal(t, []secrets.Fetch{{Store: "main", Mount: "secret", Path: "app"}, {Store: "main", Mount: "secret", Path: "app", Refetch: true}},
		endResult(e.onlyEnd(t).id).SecretFetches)
}

// A refetched credential keeps the login name of the one it replaces
// (Ruling T1-a).
func TestRefetchKeepsUsername(t *testing.T) {
	e, _, _ := newRefEnv(t)
	s := e.open(t, "fake", KindExec)
	s.Secret.Username = "wb_admin"
	sec, err := e.p.hooks(s).RefreshCredential(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "wb_admin", sec.Username)
	e.p.abort(s)
}

// RefreshCredential is set for a session from a reference and for mcp (the
// server's RPC); every other session has none.
func TestRefreshCredentialOnlyForRefs(t *testing.T) {
	e := newPipeEnv(t, 10)
	s := e.open(t, "fake", KindExec)
	assert.Nil(t, e.p.hooks(s).RefreshCredential, "a stored value is never refetched")
	e.p.abort(s)

	mcp := &Session{ID: uuid.New(), Resource: Resource{ID: uuid.New(), Type: "mcp"}, Secret: Secret{Kind: "bearer", Value: []byte("tok")}}
	refresh := e.p.hooks(mcp).RefreshCredential
	require.NotNil(t, refresh)
	_, err := refresh(t.Context())
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "the server's RPC, not the resolver")
}

// After a login retried with a refetched value, the session output masks
// the new value as it masks the first one.
func TestRefetchedSecretMasked(t *testing.T) {
	const fresh = "fr3sh-s3cr3t-marker"
	e, store, _ := newRefEnv(t)
	e.f.with(func(f *fakeControl) { f.policy.maskOutput = "all" })
	s := e.open(t, "fake", KindExec)
	store.set(func(f *storeFake) { f.value = []byte(fresh) })
	var out strings.Builder
	s.Exec = &Exec{Stdout: &out, Stderr: io.Discard, SetExitStatus: func(int) {}}
	var cell []byte
	require.NoError(t, e.p.Run(t.Context(), s, funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(ctx context.Context, s *Session) error {
		err := LoginWithRefetch(ctx, s, func(sec Secret) error {
			if string(sec.Value) != fresh {
				return ErrTargetAuth
			}
			return nil
		})
		if err != nil {
			return err
		}
		cell = HooksFrom(ctx).Mask([]byte("cell " + fresh + " " + valueMarker))
		_, err = fmt.Fprintf(s.Exec.Stdout, "pw=%s old=%s\n", fresh, valueMarker)
		return err
	}}))
	assert.Equal(t, "pw=[masked] old=[masked]\n", out.String())
	assert.Equal(t, "cell [masked] [masked]", string(cell))
}

// A store failing the refetch ends RefreshCredential with a clean error; the
// error, the log (one line) and end.json hold no value, rejected or fetched.
func TestRefetchFailureClean(t *testing.T) {
	e, store, _ := newRefEnv(t)
	debugDefault(t, e)
	s := e.open(t, "fake", KindExec)
	store.set(func(f *storeFake) { f.err = sdksecrets.ErrUnavailable })
	_, err := e.p.hooks(s).RefreshCredential(t.Context())
	requireCleanError(t, err, "refetch")
	e.p.abort(s)

	assert.Equal(t, 1, strings.Count(e.log.String(), "session: credential refetch failed"))
	if leaks(e.log.String()) {
		t.Fatal("the log holds secret material")
	}
	fetches := endResult(e.onlyEnd(t).id).SecretFetches
	require.Len(t, fetches, 2)
	assert.True(t, fetches[1].Refetch)
	assert.NotEmpty(t, fetches[1].Error)
	raw, err := json.Marshal(fetches)
	require.NoError(t, err)
	if leaks(string(raw)) {
		t.Fatal("end.json holds secret material")
	}
}

// After a login retried with a refetched value, the connector error and
// panic in the log and a query denial hide both values.
func TestRefetchedSecretRedacted(t *testing.T) {
	const fresh = "fr3sh-s3cr3t-marker"
	e, store, _ := newRefEnv(t)
	var denial string
	run := func(fail func() error) error { // opens with the old value, refetches the new one
		store.set(func(f *storeFake) { f.value = []byte(valueMarker) })
		s := e.open(t, "fake", KindExec)
		store.set(func(f *storeFake) { f.value = []byte(fresh) })
		return e.p.Run(t.Context(), s, funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(ctx context.Context, s *Session) error {
			if err := LoginWithRefetch(ctx, s, func(sec Secret) error {
				if string(sec.Value) != fresh {
					return ErrTargetAuth
				}
				return nil
			}); err != nil {
				return err
			}
			denial = queryDenialOf(s, ApprovalInput{Command: "select '" + valueMarker + "', '" + fresh + "'"}).GetTarget()
			return fail()
		}})
	}
	both := "old=" + valueMarker + " new=" + fresh
	require.Error(t, run(func() error { return errors.New(both) }))
	require.Error(t, run(func() error { panic(both) }))

	assert.Equal(t, "select '[redacted]', '[redacted]'", denial)
	logs := e.log.String()
	require.Contains(t, logs, "session: connector failed")
	require.Contains(t, logs, "session: connector panic")
	assert.NotContains(t, logs, valueMarker)
	assert.NotContains(t, logs, fresh)
}
