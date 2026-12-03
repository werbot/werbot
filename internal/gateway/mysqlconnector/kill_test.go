package mysqlconnector

import (
	"context"
	"net"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

func TestKillWaitsBeforeNextCommand(t *testing.T) {
	g, _, _ := agentGW(t, agentOpts{db: mysqltest.Options{Rows: 5, RowWidth: 3},
		limits: gateway.AgentLimits{MaxRows: 1, MaxResultBytes: 1 << 20, StatementTimeout: 30 * time.Second, MaxQueries: 100}})
	for range 3 {
		_, err := g.cli.Execute("SELECT c FROM t")
		require.Equal(t, uint16(1317), unwrapMy(t, err).Code)
		_, err = g.cli.Execute("DO 1")
		require.NoError(t, err)
		q := g.db.Queries()
		require.Equal(t, "DO 1", q[len(q)-1], "the kill of the cut reply finished before the next command")
		require.Equal(t, "KILL QUERY "+threadOf(t, g.db, 0), q[len(q)-2])
	}
}

// killPair is session a of user u on resource r and the database thread
// of a; b opens more sessions on a's database.
type killPair struct {
	a      *gw
	u, r   uuid.UUID
	gwID   string // a's handshake id, as the client knows it
	thread string // a's database thread
}

func newKillPair(t *testing.T) killPair {
	t.Helper()
	p := killPair{u: uuid.New(), r: uuid.New()}
	p.a = serveGW(t, gwOpts{user: p.u, resource: p.r})
	p.gwID = strconv.FormatUint(uint64(p.a.cli.GetConnectionID()), 10)
	p.thread = threadOf(t, p.a.db, 0)
	return p
}

func (p killPair) b(t *testing.T, user, resource uuid.UUID) *gw {
	t.Helper()
	return serveGW(t, gwOpts{on: p.a.db, user: user, resource: resource})
}

func TestKillTranslatedSameUser(t *testing.T) {
	p := newKillPair(t)
	require.NotEqual(t, p.gwID, p.thread)
	b := p.b(t, p.u, p.r)
	_, err := b.cli.Execute("KILL QUERY " + p.gwID)
	require.NoError(t, err)
	require.True(t, sent(p.a.db, "KILL QUERY "+p.thread), "the gateway id names a's database thread")
	require.False(t, sent(p.a.db, "KILL QUERY "+p.gwID))
	require.Equal(t, mysql.OK_HEADER, b.cmd(t, append([]byte{mysql.COM_PROCESS_KILL}, le32(p.a.cli.GetConnectionID())...)...)[0])
	require.True(t, sent(p.a.db, "KILL CONNECTION "+p.thread), "COM_PROCESS_KILL too")
	entryOf(t, p.a.entries(t), "cancel", "KILL QUERY "+p.gwID) // a's querylog shows the cancel
	entryOf(t, b.entries(t), "query", "KILL QUERY "+p.thread)
}

func TestKillOtherUserNotTranslated(t *testing.T) {
	p := newKillPair(t)
	for _, b := range []*gw{p.b(t, uuid.New(), p.r), p.b(t, p.u, uuid.New())} {
		_, err := b.cli.Execute("kill " + p.gwID)
		require.NoError(t, err)
	}
	require.Equal(t, 2, count(p.a.db, "kill "+p.gwID), "another user's or resource's KILL goes as typed")
	require.False(t, sent(p.a.db, "KILL "+p.thread))
}

func TestKillForeignThreadDenied(t *testing.T) {
	p := newKillPair(t)
	const refused = "werbot: query denied: thread belongs to another session"
	for _, b := range []*gw{p.b(t, uuid.New(), p.r), p.b(t, p.u, uuid.New())} {
		_, err := b.cli.Execute("KILL QUERY " + p.thread)
		require.Equal(t, deniedErr(refused), unwrapMy(t, err))
		require.Equal(t, deniedErr(refused), errOf(t, b.cmd(t, append([]byte{mysql.COM_PROCESS_KILL}, le32(p.a.db.Logins()[0].ID)...)...)))
		_, err = b.cli.Execute("KILL 99")
		require.NoError(t, err, "an id no session of this gateway has goes as typed")
		require.Equal(t, "deny", entryOf(t, b.entries(t), "query", "KILL QUERY "+p.thread).Decision)
	}
	require.False(t, sent(p.a.db, "KILL QUERY "+p.thread))
	_, err := p.b(t, p.u, p.r).cli.Execute("KILL QUERY " + p.thread)
	require.NoError(t, err, "the same user's session on the same resource may kill it")
}

func TestKillRegistryCleanup(t *testing.T) {
	p := newKillPair(t)
	id := p.a.cli.GetConnectionID()
	kills.Lock()
	_, live := kills.m[id]
	kills.Unlock()
	require.True(t, live)
	p.a.entries(t) // a ends
	kills.Lock()
	_, live = kills.m[id]
	kills.Unlock()
	require.False(t, live, "an ended session leaves the registry")
	b := p.b(t, p.u, p.r)
	_, err := b.cli.Execute("KILL QUERY " + p.gwID)
	require.NoError(t, err)
	require.True(t, sent(p.a.db, "KILL QUERY "+p.gwID), "an ended session's id goes as typed")
}

func TestParseKill(t *testing.T) {
	for text, want := range map[string]struct {
		id  uint32
		mod string
		ok  bool
	}{
		"KILL 5":              {5, "", true},
		"  kill query 12 ;  ": {12, " query", true},
		"KILL\tCONNECTION\n7": {7, "\tCONNECTION", true},
		"KILL 4294967296":     {0, "", false},
		"KILL QUERY":          {0, "", false},
		"KILL 5; SELECT 1":    {0, "", false},
		"SELECT 'KILL 5'":     {0, "", false},
		"KILLQUERY 5":         {0, "", false},
	} {
		id, mod, ok := parseKill(text)
		require.Equal(t, want.ok, ok, text)
		if ok {
			require.Equal(t, want.id, id, text)
			require.Equal(t, want.mod, mod, text)
		}
	}
}

func TestKillQueryEndedThread(t *testing.T) {
	db := startDB(t, mysqltest.Options{Errors: map[string]*mysql.MyError{
		"KILL QUERY 5": {Code: mysql.ER_NO_SUCH_THREAD, State: "HY000", Message: "Unknown thread id: 5"},
		"KILL QUERY 6": {Code: mysql.ER_KILL_DENIED_ERROR, State: "HY000", Message: "You are not owner of thread 6"}}})
	s, cfg := testSession(), configOf(t, db)
	l := dbLogin{User: "app", DB: "gone", Secret: s.Secret}
	require.NoError(t, killQuery(t.Context(), s.Dial, cfg, l, 5), "a thread that ended is no error")
	require.Equal(t, uint16(mysql.ER_KILL_DENIED_ERROR), unwrapMy(t, killQuery(t.Context(), s.Dial, cfg, l, 6)).Code)
	require.Equal(t, "", db.Logins()[0].DB, "the kill names no database")
}

func TestKillCancelLoggedOnlyWhenAllowed(t *testing.T) {
	p := newKillPair(t)
	b := serveGW(t, gwOpts{on: p.a.db, user: p.u, resource: p.r, hooks: gateway.SessionHooks{PDP: &connectortest.PDP{Rule: denyKill}}})
	_, err := b.cli.Execute("KILL QUERY " + p.gwID)
	require.Equal(t, deniedErr("werbot: query denied: no"), unwrapMy(t, err))
	for _, e := range p.a.entries(t) {
		require.NotEqual(t, "cancel", e.Kind, "a refused KILL cancels nothing")
	}
}

// The KILL QUERY of a cut reply ends before the gateway's own follow-up
// reads on the session's thread (a text with a lexing word is followed by
// the lexing read), and the client reads ERR 1317 before the kill ends.
func TestKillJoinedBeforeFollowUpQuery(t *testing.T) {
	release := make(chan struct{})
	var dials atomic.Int32
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) > 1 { // the kill's connection waits until the client read the cut reply
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return tcpDial(ctx, network, addr)
	}
	g, _, _ := agentGW(t, agentOpts{db: mysqltest.Options{Rows: 5, RowWidth: 3}, dial: dial,
		limits: gateway.AgentLimits{MaxRows: 1, MaxResultBytes: 1 << 20, StatementTimeout: 30 * time.Second, MaxQueries: 100}})
	const text = "SELECT c FROM user_names" // "names": the lexing state is read after it
	_, err := g.cli.Execute(text)
	require.Equal(t, uint16(1317), unwrapMy(t, err).Code, "the client reads the cut reply while the kill waits")
	close(release)
	require.NoError(t, g.cli.Ping())
	q := g.db.Queries()
	i := slices.Index(q, text)
	require.Equal(t, []string{text, "KILL QUERY " + threadOf(t, g.db, 0), lexingQuery}, q[i:], "the kill lands before the lexing read")
}
