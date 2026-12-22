package app

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
)

// Access to a cluster is the policy's decision: a member it allows gets a
// token, without a permit and for another organization's cluster nothing shows.
func TestOpenAppTokenAccess(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a, b := s.appOrg(t), s.appOrg(t)
	cluster := func(o appOrg) uuid.UUID {
		t.Helper()
		var pool uuid.UUID
		require.NoError(t, s.pool.QueryRow(o.ctx, "SELECT gateway_id FROM resource WHERE id = $1", o.site).Scan(&pool))
		res, err := s.d.Inventory.Create(o.ctx, o.org, inventory.CreateInput{Name: "prod", Type: "kubernetes", GatewayID: &pool,
			Config: &kubernetesv1.Config{Mode: "kubeconfig", Server: "https://127.0.0.1:6443"}})
		require.NoError(t, err)
		return res.ID
	}
	own, foreign := cluster(a), cluster(b)
	mux := http.NewServeMux()
	mountApps(mux, s.d, nil, nil, connect.WithInterceptors(validate.NewInterceptor()))
	p := principal.Principal{UserID: a.uid, OrgID: a.org, Role: "owner", AuthMethod: principal.AuthMethodCookie, SessionID: a.session}
	srv := httptest.NewServer(clientip.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(principal.With(r.Context(), p)))
	})))
	t.Cleanup(srv.Close)
	c := werbotv1connect.NewAppServiceClient(srv.Client(), srv.URL)
	hidden := func(id uuid.UUID, why string) {
		t.Helper()
		_, err := openToken(c, id)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), why)
		assert.ErrorContains(t, err, consoleNotFound, why)
	}

	hidden(own, "no binding")
	s.bind(a.ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: a.uid.String(), ResourceId: own.String()})
	m, err := openToken(c, own)
	require.NoError(t, err, "positive control")
	assert.Equal(t, "https://prod."+testAppsDomain, m.GetUrl())
	hidden(foreign, "a cluster of another organization")
	hidden(uuid.New(), "an unknown resource")
	_, err = s.d.Policy.CreateCustomPolicy(a.ctx, a.org, policy.CustomPolicyInput{Name: "closed", Enabled: true,
		Cedar: `forbid (principal, action == Werbot::Action::"kubernetes.connect", resource);`})
	require.NoError(t, err)
	hidden(own, "a forbid")
	var issued int
	require.NoError(t, s.pool.QueryRow(a.ctx, "SELECT count(*) FROM app_session").Scan(&issued))
	assert.Equal(t, 1, issued, "only the positive control")
}
