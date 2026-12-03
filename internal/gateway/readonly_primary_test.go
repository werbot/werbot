package gateway

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

// A check of a type with ReadonlyPrimary also asks for the primary slot of
// the same configuration and passes it; the check version stays the agent
// credential's; neither credential reaches the detail. A primary the server
// does not give is error without a check (Ruling G1). Other types never ask.
func TestReadonlyChecksFetchPrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := useRO(t, func(context.Context) (string, string) { return ReadonlyHasWrite, "seen primary-pw and agent-pw" })
		r := rores(1, "pending", 77)
		r.Type = "rocheckp"
		e := newROEnv(r)
		e.creds.set(func(c *probeCreds) { c.primary = Secret{Kind: "password", Value: []byte("primary-pw")} })
		e.pass(t.Context())
		require.Equal(t, []credAsk{{uid(1), 77, "agent_readonly"}, {uid(1), 77, "primary"}}, e.creds.asked())
		calls := f.calls()
		require.Len(t, calls, 1)
		if !bytes.Equal(calls[0].primary.Value, []byte("primary-pw")) || !bytes.Equal(calls[0].agent.Value, []byte("agent-pw")) {
			t.Fatal("the check must get the primary and the agent credential")
		}
		status, detail, version := readonlyOf(e.h.take())
		require.Equal(t, ReadonlyHasWrite, status)
		require.EqualValues(t, 5, version)
		if strings.Contains(detail, "primary-pw") || strings.Contains(detail, "agent-pw") {
			t.Fatal("a readonly detail carries a credential")
		}

		e.creds.set(func(c *probeCreds) { c.version, c.primaryErr = 6, errors.New("not found") })
		e.pass(t.Context())
		require.Len(t, f.calls(), 1, "no check without the primary credential")
		status, detail, version = readonlyOf(e.h.take())
		require.Equal(t, [3]any{ReadonlyError, "primary credential unavailable", int64(6)}, [3]any{status, detail, version})

		useRO(t, nil)
		e = newROEnv(rores(2, "pending", 78))
		e.creds.set(func(c *probeCreds) { c.primary = Secret{Kind: "password", Value: []byte("primary-pw")} })
		e.pass(t.Context())
		require.Equal(t, []credAsk{{uid(2), 78, "agent_readonly"}}, e.creds.asked(), "a type without ReadonlyPrimary never asks for it")
	})
}
