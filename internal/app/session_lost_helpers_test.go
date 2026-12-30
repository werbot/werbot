//go:build unix

package app

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// lostStand is a gateway behind a link that can go away, with the resources "box" (ssh)
// and "pg" (postgres). A lost control plane does not end its sessions.
type lostStand struct {
	*stack
	addr     string // SSH address of the gateway
	link     *cutProxy
	instance uuid.UUID
	box, pg  uuid.UUID
	db       *pgconn.Config
}

func newLostStand(t *testing.T) *lostStand {
	t.Helper()
	s := &lostStand{stack: startStack(t)}
	s.write(t, "UPDATE org_setting SET lock_mode = 'best_effort'")
	_, dburl := dbtest.New(t)
	var err error
	s.db, err = pgconn.ParseConfig(dburl)
	require.NoError(t, err)
	host, port := hostPort(t, s.target.Addr)
	s.box = s.createResource(t, s.gatewayID, "box", "ssh", &sshv1.Config{Host: host, Port: port, Login: "root", PortForwarding: true}, s.target.Password, true)
	s.pg = s.createResource(t, s.gatewayID, "pg", "postgres", &postgresv1.Config{Host: s.db.Host, Port: uint32(s.db.Port), Database: s.db.Database,
		Username: s.db.User, Sslmode: "disable"}, s.db.Password, false)
	s.addr, s.link = s.gatewayBehind(t)
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT id FROM gateway_instance ORDER BY created_at DESC LIMIT 1").Scan(&s.instance))
	return s
}

func (s *lostStand) write(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := s.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// silentFor makes the gateway silent for d by the clock of the database.
func (s *lostStand) silentFor(t *testing.T, d time.Duration) {
	t.Helper()
	s.write(t, "UPDATE gateway_instance SET last_seen_at = now() - $2::interval WHERE id = $1", s.instance, d)
}

// lose ends the sessions of the silent gateway as the job of the server does.
func (s *lostStand) lose(t *testing.T) {
	t.Helper()
	s.silentFor(t, 3*time.Minute)
	_, err := s.services(t).Sessions.EndLost(t.Context(), session.EndLostAfter)
	require.NoError(t, err)
}

// lostPerson is somebody with a shell, a forward and a database session through the gateway.
type lostPerson struct {
	user uuid.UUID
	ids  []uuid.UUID
	uses []func() error // uses each session once
}

func (s *lostStand) person(t *testing.T) *lostPerson {
	t.Helper()
	p := &lostPerson{user: dbtest.User(t, s.pool, s.orgID(t), principal.RoleMember)}
	login, key := s.sshKeyOf(t, supportPerson{user: p.user})
	for _, r := range []uuid.UUID{s.box, s.pg} {
		_, err := s.api.acc.CreateBinding(t.Context(), connect.NewRequest(&werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: p.user.String(), ResourceId: r.String()}))
		require.NoError(t, err)
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		for res, target := range map[string]string{"box": s.target.EchoAddr, "pg": s.pgTarget()} {
			c, _, err := s.dial(s.addr, login+"+"+res, key)
			require.NoError(ct, err)
			nc, err := c.Dial("tcp", target)
			_ = c.Close()
			require.NoError(ct, err)
			_ = nc.Close()
		}
	}, settle, 100*time.Millisecond, "the bindings reach the gateway")
	require.Eventually(t, func() bool {
		return s.count(t, "SELECT count(*) FROM session WHERE user_id = $1 AND ended_at IS NULL", p.user) == 0
	}, settle, 50*time.Millisecond)

	client, _, err := s.dial(s.addr, login+"+box", key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	shell := openConsole(t, client)
	p.opened(t, s, echoOf(shell.stdin, shell.out, "\r"))
	forward, err := client.Dial("tcp", s.target.EchoAddr)
	require.NoError(t, err)
	got := &syncBuffer{}
	go func() { _, _ = io.Copy(got, forward) }()
	p.opened(t, s, echoOf(forward, got, "."))

	ofDB, _, err := s.dial(s.addr, login+"+pg", key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ofDB.Close() })
	cfg, err := pgx.ParseConfig("postgres://x@" + s.pgTarget() + "/" + s.db.Database + "?sslmode=disable")
	require.NoError(t, err)
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return ofDB.Dial("tcp", s.pgTarget()) }
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	p.opened(t, s, func() error { _, err := conn.Exec(t.Context(), "SELECT 1"); return err })
	return p
}

func (s *lostStand) pgTarget() string { return "pg:" + strconv.Itoa(int(s.db.Port)) }

// opened adds the session that p has just opened and that use uses.
func (p *lostPerson) opened(t *testing.T, s *lostStand, use func() error) {
	t.Helper()
	require.NoError(t, use())
	var id uuid.UUID
	require.Eventually(t, func() bool {
		return s.sys.QueryRow(t.Context(), "SELECT id FROM session WHERE user_id = $1 AND ended_at IS NULL AND NOT id = ANY($2)", p.user, append([]uuid.UUID{}, p.ids...)).Scan(&id) == nil
	}, settle, 50*time.Millisecond)
	p.ids, p.uses = append(p.ids, id), append(p.uses, use)
}

// echoOf writes a new word with end to w and waits for it in out.
func echoOf(w io.Writer, out *syncBuffer, end string) func() error {
	n := 0
	return func() error {
		n++
		word := fmt.Sprintf("word%d", n)
		if _, err := io.WriteString(w, word+end); err != nil {
			return err
		}
		for stop := time.Now().Add(2 * time.Second); time.Now().Before(stop); time.Sleep(10 * time.Millisecond) {
			if strings.Contains(out.String(), word) {
				return nil
			}
		}
		return fmt.Errorf("no echo of %s", word)
	}
}

// goOn expects that every session of ps works.
func (s *lostStand) goOn(t *testing.T, what string, ps ...*lostPerson) {
	t.Helper()
	for i, p := range ps {
		for j, use := range p.uses {
			require.NoError(t, use(), "%s: person %d, session %d", what, i, j)
		}
	}
}

// over waits until every session of ps has ended as terminated and expects that none works.
func (s *lostStand) over(t *testing.T, what string, ps ...*lostPerson) {
	t.Helper()
	for i, p := range ps {
		require.Eventually(t, func() bool {
			return s.count(t, "SELECT count(*) FROM session WHERE id = ANY($1) AND ended_at IS NOT NULL AND lost_at IS NULL AND end_reason = 'terminated'", p.ids) == len(p.ids)
		}, 40*time.Second, 50*time.Millisecond, "%s: person %d", what, i)
		for j, use := range p.uses {
			require.Error(t, use(), "%s: person %d, session %d", what, i, j)
		}
	}
}

// actions are the events about session id, in their order.
func (s *lostStand) actions(t *testing.T, id uuid.UUID) (actions []string) {
	t.Helper()
	rows, err := s.sys.Query(t.Context(), `SELECT action FROM audit_event
		WHERE (target_id = $1 OR data->>'session_id' = $1) AND action LIKE 'session.%' ORDER BY created_at, id`, id.String())
	require.NoError(t, err)
	actions, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return actions
}
