package tenancy

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// specLeaks: a spec case runs through check like Auto: B's owner as the
// caller reads B's resource that only the seed holds (no B name in it), so
// the answer carries a seed id of B's trace and the answer hook sees it; a
// control refused for its ids fails the check.
func specLeaks(t *testing.T, srv *werbottest.Server, e Env) {
	t.Helper()
	get := methods()["/werbot.v1.ResourceService/GetResource"]
	env := Env{Srv: srv, A: e.A, B: e.B, AIDs: idMap(e.A), BIDs: idMap(e.B)}
	var bResource uuid.UUID
	var bodies []string
	asB := spec{
		as: func(t testing.TB, _ Env) *http.Client { return srv.ClientAs(t, e.B, e.B.Owner) },
		seed: func(t testing.TB, _ Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
			var id uuid.UUID
			require.NoError(t, srv.Pool.QueryRow(t.Context(), `INSERT INTO resource (org_id, name, type, category, config)
				VALUES ($1, $2, 'ssh', 'servers', '{}') RETURNING id`, tn.ID, "plain-"+uuid.NewString()[:8]).Scan(&id))
			if isB {
				bResource = id
			}
			return map[string]uuid.UUID{"ResourceService.id": id}
		},
		answer: func(_ testing.TB, _ Env, body string) { bodies = append(bodies, body) },
	}
	err := asB.err(t, env, get)
	assert.ErrorContains(t, err, "tenancy: the answer with B's ids carries B's")
	require.Len(t, bodies, 1, "the answer hook sees the OK answer")
	assert.Contains(t, bodies[0], bResource.String())

	err = autoErr(t, env, get, "", probe{caller: e.A, user: e.A.Owner, attack: env.BIDs, control: env.BIDs})
	assert.ErrorContains(t, err, "tenancy: control with A's ids: not_found")
}
