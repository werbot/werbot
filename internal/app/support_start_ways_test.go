package app

import (
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
)

// TestSupportStartEveryWay: the server decides about support for every type and kind, by
// whatever front and transport the session comes: only the resource bound to the person opens.
func TestSupportStartEveryWay(t *testing.T) {
	s := newSupportPolicy(t)
	for _, typ := range connector.Types() {
		var bound, other uuid.UUID
		for i, id := range []*uuid.UUID{&bound, &other} {
			*id = dbtest.Resource(t, s.pool, s.f.OrgID, fmt.Sprintf("way-%s-%d", strings.ReplaceAll(typ.Name, "_", "-"), i), nil)
			s.exec(t, `UPDATE resource SET gateway_id = $3, type = $2::text, config = CASE $2::text WHEN 'echo' THEN '"x"'::jsonb WHEN 'site' THEN '{"upstream": "https://app.example.test"}' ELSE config END WHERE id = $1`,
				*id, typ.Name, s.f.GatewayID)
		}
		s.bind(s.owner, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: s.staff.String(), ResourceId: bound.String()})
		for _, kind := range typ.Kinds {
			for _, way := range [][2]string{{"ssh", "tcp"}, {"ssh", "relay"}, {"ssh", "ws"}, {"web", "internal"}} {
				in := s.starts(s.staff, string(kind))
				in.Front, in.Transport = way[0], way[1]
				if kind == connector.KindStream || kind == connector.KindDatagram {
					in.Target = "db:5432"
				}
				if kind == connector.KindHTTP {
					in.AppSessionID = new(s.appSession(t, bound))
				}
				in.ResourceID = bound
				assert.NoError(t, s.begin(t, in), "%s %s %v", typ.Name, kind, way)
				if kind == connector.KindHTTP {
					in.AppSessionID = new(s.appSession(t, other))
				}
				in.ResourceID = other
				assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(s.begin(t, in)), "%s %s %v", typ.Name, kind, way)
			}
		}
	}
}

// appSession is a live app session of staff for resource: a session of kind http has one.
func (s supportPolicy) appSession(t *testing.T, resource uuid.UUID) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `WITH u AS (INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
			VALUES (sha256(gen_random_uuid()::text::bytea), $2, $1, now() + interval '1 hour') RETURNING id)
		INSERT INTO app_session (org_id, user_id, gateway_id, resource_id, token_hash, user_session_id, expires_at)
			SELECT $1, $2, $3, $4, sha256(gen_random_uuid()::text::bytea), u.id, now() + interval '1 hour' FROM u RETURNING id`,
		s.f.OrgID, s.staff, s.f.GatewayID, resource).Scan(&id))
	return id
}

// TestSupportStartNewRule: a rule about the command or the kind that the gateway may not
// know yet counts at the start.
func TestSupportStartNewRule(t *testing.T) {
	s := newSupportPolicy(t)
	s.bindStaff(t)
	forbid := func(name, action, when string) {
		_, err := s.d.Policy.CreateCustomPolicy(s.owner, s.f.OrgID, policy.CustomPolicyInput{Name: name, Enabled: true,
			Cedar: `forbid (principal, action == Werbot::Action::"` + action + `", resource) when { ` + when + ` };`})
		require.NoError(t, err)
	}
	ls, rm, shell := s.starts(s.staff, "exec"), s.starts(s.staff, "exec"), s.starts(s.staff, "terminal")
	rm.Command = "rm -rf /srv"
	require.NoError(t, s.begin(t, rm), "without the rule")
	forbid("no rm", "ssh.exec", `context.command like "rm *"`)
	require.NoError(t, s.begin(t, ls))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(s.begin(t, rm)), "command")

	require.NoError(t, s.begin(t, shell), "without the rule")
	forbid("no terminal", "ssh.connect", `context.kind == "terminal"`)
	require.NoError(t, s.begin(t, ls))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(s.begin(t, shell)), "kind")
}

// TestSupportStartAcrossAccesses: the access that has the binding ends and the next one
// starts while the server decides: the sign-in belongs to the first, so nothing starts.
func TestSupportStartAcrossAccesses(t *testing.T) {
	s := newSupportPolicy(t)
	s.bindStaff(t)
	at, err := s.d.Sessions.Now(t.Context())
	require.NoError(t, err)
	in := s.starts(s.staff, "exec")
	in.AuthAt = at
	require.NoError(t, s.begin(t, in), "in its access")

	gate := s.gate(t, "mfa_rule") // read after the bindings and before the list of support
	got := make(chan error, 1)
	go func() { got <- s.begin(t, in) }()
	gate.reached(t)
	s.again(t)
	gate.open(t)
	require.ErrorIs(t, <-got, session.ErrSessionsRevoked)
	var n int
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT count(*) FROM session WHERE user_id = $1", s.staff).Scan(&n))
	assert.Equal(t, 1, n, "only the first")
}
