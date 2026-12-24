package gateway_test

import (
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// TestTargetConnectionEndsWithTheGrant: the connection to the target has the life of the
// session, here one that the time of a grant ends. No new policy arrives then, and the
// client asks for nothing at that moment.
func TestTargetConnectionEndsWithTheGrant(t *testing.T) {
	for name, db := range map[string]func(t *testing.T) (target endTarget, commands func() int){
		"postgres": grantPostgres, "mysql": grantMySQL,
	} {
		for client, reads := range map[string]bool{"client reads": true, "client does not read": false} {
			t.Run(name+"/"+client, func(t *testing.T) {
				t.Parallel()
				target, commands := db(t)
				grantEnds(t, name, target, commands, reads)
			})
		}
	}
}

func grantEnds(t *testing.T, typ string, target endTarget, commands func() int, reads bool) {
	tap := connectortest.NewTap(t, target.addr)
	host, port := splitAddr(t, tap.Addr)
	g := gateway.NewEndGateway(t, true, (&dialLog{}).dial)
	end := time.Now().Truncate(time.Second).Add(3 * time.Second)
	g.GrantUntil(t, end)
	f := newFront(t)
	done := g.Run(t.Context(), t, realConnectors[typ], func(s *gateway.Session) {
		f.as(s, gateway.KindStream)
		target.session(s, host, port)
	})
	target.greet(t, f)
	if reads {
		go func() { _, _ = io.Copy(io.Discard, f.user) }()
	} else {
		f.stick()
	}
	send(t, f, target.request)
	require.Eventually(t, func() bool { return commands() == 1 }, time.Second, time.Millisecond, "a command runs before the end")
	time.Sleep(time.Until(end.Add(-50 * time.Millisecond)))
	require.Positive(t, tap.State().Open, "positive control")

	time.Sleep(time.Until(end))
	require.Eventually(t, func() bool { return tap.State().Open == 0 }, endWithin, time.Millisecond, "the connection to the target is open")
	f.markEnd()
	go func() { _, _ = f.user.Write(target.request) }() // fails, or nobody takes it
	if !reads {
		f.release()
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	require.Eventually(t, func() bool { return slices.Equal(g.Ended(), []string{"access_revoked"}) }, 5*time.Second, time.Millisecond)
	assert.Equal(t, 1, commands(), "a command ran after the end")
	assert.Empty(t, f.output(), "output after the end")
}

func grantPostgres(t *testing.T) (endTarget, func() int) {
	var ran atomic.Int64
	query, err := (&pgproto3.Query{String: "select 1"}).Encode(nil)
	require.NoError(t, err)
	return endTarget{addr: serveTCP(t, servePostgres(func(string) { ran.Add(1) })), session: postgresSession, greet: postgresLogin, request: query},
		func() int { return int(ran.Load()) }
}

func grantMySQL(t *testing.T) (endTarget, func() int) {
	db := mysqltest.Start(t, mysqltest.Options{User: "app", Password: endPassword, Rows: 1, RowWidth: 10})
	return endTarget{addr: db.Addr, session: mysqlSession, greet: mysqlLogin, request: mysqlQuery}, func() (n int) {
		for _, q := range db.Queries() {
			if strings.EqualFold(q, "SELECT c") {
				n++
			}
		}
		return n
	}
}
