package tenancy

import (
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// caOf is a seed that gives B its CAs and its workload CA, both made on
// first use, through B's owner before the baseline; rotating also starts
// the rotation of the user CA (already rotating: FailedPrecondition, kept)
// of B and of A, so a forced finish of A's reaches the UPDATE. Without
// rotating, A's CAs are made by the calls themselves.
func caOf(rotating bool) func(testing.TB, Env, werbottest.Tenant, bool) map[string]uuid.UUID {
	return func(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
		t.Helper()
		if !isB && !rotating {
			return nil
		}
		hc, ctx := e.Srv.ClientAs(t, tn, tn.Owner), t.Context()
		ca := werbotv1connect.NewCAServiceClient(hc, e.Srv.URL)
		_, err := ca.ListCAs(ctx, connect.NewRequest(&werbotv1.ListCAsRequest{}))
		require.NoError(t, err)
		_, err = werbotv1connect.NewSecretStoreServiceClient(hc, e.Srv.URL).GetWorkloadIdentity(ctx,
			connect.NewRequest(&werbotv1.GetWorkloadIdentityRequest{}))
		require.NoError(t, err)
		if rotating {
			_, err = ca.StartRotation(ctx, connect.NewRequest(&werbotv1.StartRotationRequest{Purpose: "user"}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				require.NoError(t, err)
			}
		}
		return nil
	}
}

// caNotB fails when an OK answer carries a public key of B's CAs (current
// or next; its base64) or B's workload CA certificate (the whole PEM).
func caNotB(t testing.TB, e Env, body string) {
	t.Helper()
	rows, err := e.Srv.Pool.Query(t.Context(), `SELECT public_key FROM org_ca WHERE org_id = $1
		UNION ALL SELECT next_public_key FROM org_ca WHERE org_id = $1 AND next_public_key IS NOT NULL
		UNION ALL SELECT cert_pem FROM workload_ca WHERE org_id = $1`, e.B.ID)
	require.NoError(t, err)
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(keys), 4, "control: B has its user, target and host CAs and its workload CA")
	var answer any
	require.NoError(t, json.Unmarshal([]byte(body), &answer))
	texts := caTexts(answer)
	for _, k := range keys {
		needle := strings.TrimSpace(k)
		if f := strings.Fields(k); !strings.HasPrefix(needle, "-----BEGIN") && len(f) > 1 {
			needle = f[1] // "ssh-ed25519 <base64>"
		}
		for _, s := range texts {
			assert.NotContains(t, s, needle, "tenancy: A's answer carries a key of B")
		}
	}
}

// caTexts are the strings of a decoded JSON value.
func caTexts(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, caTexts(x)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, x := range v {
			out = append(out, caTexts(x)...)
		}
		return out
	}
	return nil
}
