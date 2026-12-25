package instance_test

import (
	"bytes"
	"net/http"
	"regexp"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// stand is a served installation: the organization Acme of the instance
// admin, whom Setup made, and the clients of both services as the admin.
type stand struct {
	*werbottest.Server
	log *syncBuffer // the server's log; without SMTP it has every email
	api werbotv1connect.InstanceServiceClient
}

func newStand(t *testing.T) stand {
	t.Helper()
	log := &syncBuffer{}
	srv := werbottest.Start(t, werbottest.Options{Log: log})
	return stand{Server: srv, log: log, api: werbotv1connect.NewInstanceServiceClient(srv.Client, srv.URL)}
}

// create is CreateOrganization of OrganizationService as hc.
func (s stand) create(t *testing.T, hc *http.Client, name string) (*werbotv1.Organization, error) {
	t.Helper()
	res, err := werbotv1connect.NewOrganizationServiceClient(hc, s.URL).CreateOrganization(t.Context(),
		connect.NewRequest(&werbotv1.CreateOrganizationRequest{Name: name}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetOrganization(), nil
}

// letUsersCreate sets org_creation to users.
func (s stand) letUsersCreate(t *testing.T) {
	t.Helper()
	s.exec(t, "UPDATE installation SET org_creation = 'users'")
}

func (s stand) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := s.Pool.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// active marks subject active in org days ago.
func (s stand) active(t *testing.T, org uuid.UUID, kind string, subject uuid.UUID, days int) {
	t.Helper()
	s.exec(t, `INSERT INTO usage_daily (org_id, day, kind, subject_id)
		VALUES ($1, (now() AT TIME ZONE 'UTC')::date - $4::int, $2, $3)`, org, kind, subject, days)
}

func (s stand) count(t *testing.T, from string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, s.Pool.QueryRow(t.Context(), "SELECT count(*) FROM "+from, args...).Scan(&n))
	return n
}

func (s stand) emailOf(t *testing.T, user uuid.UUID) (email string) {
	t.Helper()
	require.NoError(t, s.Pool.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", user).Scan(&email))
	return email
}

// rows is dbtest.Rows of org without what the running server adds by itself.
func (s stand) rows(t *testing.T, org uuid.UUID) map[string]int {
	t.Helper()
	out := dbtest.Rows(t, s.Pool, org)
	delete(out, "river_job audit.export")   // audit.export.schedule queues it every 5 s for every enabled sink, without any call
	delete(out, "river_job orglife.reseal") // the server queues it for the organizations that it finds
	return out
}

// event is an audit event of the organization it was read for.
type event struct {
	Action     string
	Actor      *uuid.UUID
	ActorKind  string
	TargetType string
	TargetID   string
	Data       map[string]any
}

// by is an event of the user actor about target.
func by(actor uuid.UUID, action, targetType, target string, data map[string]any) event {
	return event{Action: action, Actor: &actor, ActorKind: "user", TargetType: targetType, TargetID: target, Data: data}
}

// events are the audit events of org (nil: of the installation), oldest
// first; it also checks that each instance.* event has the caller's address.
func (s stand) events(t *testing.T, org *uuid.UUID) []event {
	t.Helper()
	rows, err := s.Pool.Query(t.Context(), `SELECT action, actor_user_id, actor_kind, target_type, target_id, data
		FROM audit_event WHERE org_id IS NOT DISTINCT FROM $1 ORDER BY id`, org)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[event])
	require.NoError(t, err)
	assert.Zero(t, s.count(t, "audit_event WHERE org_id IS NULL AND action LIKE 'instance.%' AND ip IS NULL"), "events without an address")
	return out
}

// inviteToken waits for the invitation to email and returns its token.
func (s stand) inviteToken(t *testing.T, email string) (token string) {
	t.Helper()
	re := regexp.MustCompile(`"to":"` + regexp.QuoteMeta(email) + `".*/invite/([A-Za-z0-9_-]+)`)
	require.Eventually(t, func() bool {
		m := re.FindStringSubmatch(s.log.String())
		if m != nil {
			token = m[1]
		}
		return m != nil
	}, 20*time.Second, 50*time.Millisecond, "no invitation to %s", email)
	return token
}

// syncBuffer is a log the test reads while the server writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func assertCode(t *testing.T, code connect.Code, text string, err error, why string) {
	t.Helper()
	assert.Equal(t, code, connect.CodeOf(err), why)
	assert.ErrorContains(t, err, text, why)
}
