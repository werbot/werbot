package app

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// An MFA rule on a site applies to the browser path with the factor of the
// Werbot login: a factor older than the rule's max_age gets 403 (the front
// cannot prompt) and never reaches the app; after a step-up in Werbot the
// same browser opens the app.
func TestAppsMFA(t *testing.T) {
	a := startApps(t)
	up := startAppUpstream(t)
	id := a.addSite(t, "grafana", &sitev1.Config{Upstream: up.URL})
	host := "grafana." + e2eAppsDomain
	web := newMFAClients(a.web, a.url)
	secret := enrollTOTP(t, web) // the enrollment is a fresh factor of alice's Werbot session
	require.Equal(t, http.StatusOK, a.login(t, a.browser(t, 0, nil), host).StatusCode, "positive control: the binding is in the snapshot")

	_, err := a.api.pol.CreateMFARule(context.Background(), connect.NewRequest(&werbotv1.CreateMFARuleRequest{
		Name: "grafana-mfa", Subjects: &werbotv1.Subjects{AllUsers: true}, MaxAge: durationpb.New(time.Minute), Strength: "any",
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{id.String()}}}))
	require.NoError(t, err)
	_, err = a.pool.Exec(context.Background(), "UPDATE mfa_verification SET verified_at = now() - interval '1 hour'")
	require.NoError(t, err)

	b := a.browser(t, 0, nil)
	next := a.signIn(t, b, host)
	var res reply
	require.Eventually(t, func() bool { // the rule reaches the front's snapshot
		res = do(t, b, http.MethodGet, next, nil)
		return res.StatusCode == http.StatusForbidden
	}, 10*time.Second, 50*time.Millisecond, "a stale factor under the rule")
	assert.Equal(t, "werbot: access denied\n", res.Body)
	_, hits := up.seen()
	assert.Equal(t, http.StatusForbidden, do(t, b, http.MethodGet, next, nil).StatusCode)
	_, after := up.seen()
	assert.Equal(t, hits, after, "the denied request never reaches the app")

	stepUp(t, web, totpAt(t, secret, 0))
	res = do(t, b, http.MethodGet, next, nil)
	assert.Equal(t, http.StatusOK, res.StatusCode, "a fresh factor after the step-up")
}
