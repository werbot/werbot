package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const waitingText = "operations waiting for a reply exceed 8 MiB"

// realPostgres is a resource of a database of its own, behind a gateway with logs.
func realPostgres(t *testing.T) (s *stack, res uuid.UUID, port uint32, db string, logs *syncBuffer) {
	t.Helper()
	s, _ = startStackEnv(t, nil)
	logs = s.loggedGateway(t)
	_, url := dbtest.New(t)
	pc, err := pgconn.ParseConfig(url)
	require.NoError(t, err)
	res = s.createResource(t, s.gatewayID, "pg", "postgres", &postgresv1.Config{Host: pc.Host, Port: uint32(pc.Port),
		Database: pc.Database, Username: pc.User, Sslmode: "disable"}, pc.Password, true)
	s.resourceReady(t, "pg")
	return s, res, uint32(pc.Port), pc.Database, logs
}

// A client that sends far more than may wait behind a statement that fails
// first reads the error of the database, then why its session ended.
func TestPostgresBulkLoadAhead(t *testing.T) {
	s, res, port, db, _ := realPostgres(t)
	f := s.pgFrontend(t, port, db)
	go func() {
		for i := range 2048 { // four times the bound
			text := fmt.Sprintf("select %d where false /* %s */", i, strings.Repeat("v", 16<<10))
			if i == 0 {
				text = "select 1/0"
			}
			f.Send(&pgproto3.Parse{Query: text})
			f.Send(&pgproto3.Bind{})
			f.Send(&pgproto3.Execute{})
			if f.Flush() != nil {
				return
			}
		}
	}()
	var got [][2]string
	for len(got) < 2 {
		msg, err := f.Receive()
		require.NoError(t, err)
		if e, ok := msg.(*pgproto3.ErrorResponse); ok {
			got = append(got, [2]string{e.Severity, e.Message})
		}
	}
	assert.Equal(t, [][2]string{{"ERROR", "division by zero"}, {"FATAL", "werbot: " + waitingText}}, got)
	assert.Equal(t, "error", s.endReason(t, endedSession(t, s, res)))
}

// A client that sends everything before it reads large results cannot get the
// message of the bound: the end reason of its session and the log of the
// gateway tell it.
func TestPostgresUnreadReplies(t *testing.T) {
	s, res, port, db, logs := realPostgres(t)
	f := s.pgFrontend(t, port, db)
	f.Send(&pgproto3.Parse{Name: "s", Query: "select repeat('r', 200000) /* " + strings.Repeat("v", 60<<10) + " */"})
	for range 600 {
		f.Send(&pgproto3.Bind{PreparedStatement: "s"})
		f.Send(&pgproto3.Execute{})
	}
	f.Send(&pgproto3.Sync{})
	require.NoError(t, f.Flush())
	start := time.Now()
	var sid uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, s.sys.QueryRow(context.Background(), "SELECT id FROM session WHERE resource_id = $1 AND ended_at IS NOT NULL", res).Scan(&sid))
	}, 50*time.Second, 200*time.Millisecond)
	t.Logf("the session ended after %v", time.Since(start).Round(time.Millisecond))
	assert.Equal(t, "error", s.endReason(t, sid))
	assert.Contains(t, logs.String(), waitingText)
}

// The end of the access ends a session at once that waits for room.
func TestPostgresTerminatedInAPause(t *testing.T) {
	s, hc := startStackEnv(t, nil)
	texts := make([]string, mayWait/(lineCost+64<<10)) // few lines, for the server takes them after the end
	for i := range texts {
		texts[i] = fmt.Sprintf("select %06d /*", i) + strings.Repeat("v", 64<<10-len("select 123456 /**/")) + "*/"
	}
	addr, full := silentPostgres(t, len(texts))
	host, port := hostPort(t, addr)
	const secret = "werbot-pg-pause-secret-1c77" //nolint:gosec // the test resource password
	res := s.createResource(t, s.gatewayID, "pg", "postgres", &postgresv1.Config{Host: host, Port: port,
		Database: "app", Username: "app", Sslmode: "disable"}, secret, true)
	s.resourceReady(t, "pg")
	f := s.pgFrontend(t, port, "app")
	go func() {
		for _, text := range append(texts[:len(texts):len(texts)], pastTheBound) {
			f.Send(&pgproto3.Query{String: text})
		}
		_ = f.Flush()
	}()
	<-full
	var sid uuid.UUID
	require.NoError(t, s.sys.QueryRow(context.Background(), "SELECT id FROM session WHERE resource_id = $1", res).Scan(&sid))
	require.NoError(t, s.terminate(t, sid, "test"))
	require.Equal(t, sid, endedSession(t, s, res))
	assert.Equal(t, "terminated", s.endReason(t, sid))
	requireTexts(t, texts, s.querylog(t, hc, sid, secret), "no reply")
}
