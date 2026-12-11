package pgconnector

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// textDesc describes one text column v.
var textDesc = &pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("v"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: 0}}}

// answerTexts answers a query with a notice, a notification and an error
// whose texts hold testPAN, and a function call with a result holding it.
func answerTexts(b *pgproto3.Backend) {
	fakeLoop(b, func(msg pgproto3.FrontendMessage) {
		switch msg.(type) {
		case *pgproto3.Query:
			b.Send(&pgproto3.NoticeResponse{Severity: "NOTICE", Code: "00000", Message: "n " + testPAN, Detail: "d " + testPAN})
			b.Send(&pgproto3.NotificationResponse{PID: 1, Channel: "c", Payload: "p " + testPAN})
			b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "P0001", Message: "e " + testPAN, Detail: "d " + testPAN, Hint: "h " + testPAN,
				Where: "w " + testPAN, InternalQuery: "q " + testPAN})
		case *pgproto3.FunctionCall:
			b.Send(&pgproto3.FunctionCallResponse{Result: []byte("r " + testPAN)})
		}
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		_ = b.Flush()
	})
}

// replyTexts are the texts of the replies to a query and a function call.
func replyTexts(t *testing.T, f *pgproto3.Frontend) string {
	t.Helper()
	send(t, f, &pgproto3.Query{String: "select 1"})
	var out []string
	for _, n := range []int{1, 1} {
		for n > 0 {
			msg, err := f.Receive()
			require.NoError(t, err)
			switch m := msg.(type) {
			case *pgproto3.NoticeResponse:
				out = append(out, m.Message, m.Detail)
			case *pgproto3.NotificationResponse:
				out = append(out, m.Payload)
			case *pgproto3.ErrorResponse:
				out = append(out, m.Message, m.Detail, m.Hint, m.Where, m.InternalQuery)
			case *pgproto3.FunctionCallResponse:
				out = append(out, string(m.Result))
			case *pgproto3.ReadyForQuery:
				n--
			}
		}
		send(t, f, &pgproto3.FunctionCall{Function: 1})
	}
	return strings.Join(out, "|")
}

// The texts of notices, errors (context and internal query too),
// notifications and function results pass the filter (column "").
func TestPGReplyTextsFiltered(t *testing.T) {
	_, plain := rawClient(t, fakeProxy(t.Context(), t, answerTexts))
	require.Contains(t, replyTexts(t, plain), testPAN, "positive control")
	sf := &panFilter{}
	_, f := rawClient(t, fakeProxy(t.Context(), t, answerTexts, withFilter(sf)))
	got := replyTexts(t, f)
	require.NotContains(t, got, testPAN)
	require.Equal(t, "n [pan]|d [pan]|p [pan]|e [pan]|d [pan]|h [pan]|w [pan]|q [pan]|r [pan]", got)
	require.NotContains(t, sf.columns(), "v")
}

// answerRow answers a query with the description desc and one row of value v.
func answerRow(desc *pgproto3.RowDescription, v []byte) func(*pgproto3.Backend) {
	return func(b *pgproto3.Backend) {
		fakeLoop(b, func(pgproto3.FrontendMessage) {
			b.Send(desc)
			b.Send(&pgproto3.DataRow{Values: [][]byte{v}})
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = b.Flush()
		})
	}
}

// A row over dbproxy.MaxFilterBuffer under a filter fails the filter: the
// session ends without a byte of the row; without a filter it passes.
func TestPGRowTooLarge(t *testing.T) {
	big := bytes.Repeat([]byte("x"), dbproxy.MaxFilterBuffer)
	_, plain := rawClient(t, fakeProxy(t.Context(), t, answerRow(textDesc, big)))
	send(t, plain, &pgproto3.Query{String: "select 1"})
	require.Equal(t, []string{"D " + "67108864 bytes", "C SELECT 1", "Z I"}, trace(t, plain, 1)[1:], "positive control")

	sf := &panFilter{}
	p := fakeProxy(t.Context(), t, answerRow(textDesc, big), withFilter(sf))
	_, f := rawClient(t, p)
	send(t, f, &pgproto3.Query{String: "select 1"})
	for {
		msg, err := f.Receive()
		if err != nil {
			break
		}
		_, row := msg.(*pgproto3.DataRow)
		require.False(t, row, "no byte of the row reaches the client")
	}
	require.ErrorIs(t, p.serveErr(t), gateway.ErrFilterFailed)
	_, err := p.hooks.Filter.Cell("v", []byte("x"))
	require.ErrorIs(t, err, gateway.ErrFilterFailed, "the filter stays failed")
	require.Empty(t, sf.columns(), "the module never saw the row")
}

// orderFilter masks testPAN, rewrites "masked" to "X" (the agent's
// "[masked]" shows as "[X]" when the mask ran first) and records whether
// it ever got the resource secret.
type orderFilter struct {
	panFilter
	secret atomic.Bool
}

func (f *orderFilter) Cell(col string, v []byte) []byte {
	if bytes.Contains(v, []byte(marker)) {
		f.secret.Store(true)
	}
	return bytes.ReplaceAll(f.panFilter.Cell(col, v), []byte("masked"), []byte("X"))
}

// An agent's cell goes through the agent's mask, then the filter, which
// never gets the secret the mask removes (Ruling T3-b); the agent's byte
// limit counts what is sent: two rows whose database bytes exceed the
// limit pass whole once masked.
func TestPGFilterOrderWithAgentMask(t *testing.T) {
	row := []byte(testPAN + " " + marker)
	sent := int64(len(row) + 6 - len(testPAN) + len("[pan]") - len(marker) + len("[X]"))
	mask := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte(marker), []byte("[masked]")) }
	answer := func(b *pgproto3.Backend) {
		fakeLoop(b, func(pgproto3.FrontendMessage) {
			b.Send(textDesc)
			b.Send(&pgproto3.DataRow{Values: [][]byte{row}})
			b.Send(&pgproto3.DataRow{Values: [][]byte{row}})
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 2")})
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = b.Flush()
		})
	}
	limits := &gateway.AgentLimits{MaxRows: 10, MaxResultBytes: int64(len(row)+6) + sent, MaxQueries: 10}
	of := &orderFilter{}
	hooks := func(p *proxy) {
		p.hooks = gateway.SessionHooks{Limits: limits, Mask: mask, Filter: gateway.NewFilter(of)}
	}
	_, f := rawClient(t, fakeProxy(t.Context(), t, answer, hooks))
	send(t, f, &pgproto3.Query{String: "select 1"})
	got := trace(t, f, 1)
	require.Equal(t, []string{"D [pan] [X]", "D [pan] [X]", "C SELECT 2", "Z I"}, got[1:], "no cut: the limit counts the masked bytes")
	require.False(t, of.secret.Load(), "the filter never got the secret")

	text, err := (&limiter{mask: mask, filter: gateway.NewFilter(of)}).texts(row)
	require.NoError(t, err)
	require.Equal(t, "[pan] [X]", string(text), "reply texts in the same order")
	require.False(t, of.secret.Load(), "the filter never got the secret of a reply text")
}

// jsonDesc describes one json column j.
var jsonDesc = &pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("j"), DataTypeOID: oidJSON, DataTypeSize: -1, TypeModifier: -1}}}

// jsonError is a filter whose JSON fails.
type jsonError struct{ panFilter }

func (*jsonError) JSON([]byte) ([]byte, error) { return nil, errors.New("not a document") }

// An error of Filter.JSON on a json cell, or on a binary jsonb one, fails
// the filter: the session ends without a byte of the row.
func TestPGJSONCellFilterError(t *testing.T) {
	doc := []byte(`{"card":"` + testPAN + `"}`)
	_, plain := rawClient(t, fakeProxy(t.Context(), t, answerRow(jsonDesc, doc), withFilter(&panFilter{})))
	send(t, plain, &pgproto3.Query{String: "select 1"})
	require.Equal(t, []string{`D {"card":"[pan]"}`, "C SELECT 1", "Z I"}, trace(t, plain, 1)[1:], "positive control")

	jsonb := &pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{field("b", oidJSONB)}}
	for name, tc := range map[string]struct {
		answer func(*pgproto3.Backend)
		run    func(*pgproto3.Frontend)
	}{
		"json text": {answerRow(jsonDesc, doc), func(f *pgproto3.Frontend) { send(t, f, &pgproto3.Query{String: "select 1"}) }},
		"jsonb binary": {answerStmt(jsonb, append([]byte{1}, doc...)), func(f *pgproto3.Frontend) {
			rowsOf(t, f, prepared("s", "select 1")...)
			send(t, f, &pgproto3.Bind{PreparedStatement: "s", ResultFormatCodes: []int16{1}}, &pgproto3.Execute{}, &pgproto3.Sync{})
		}},
	} {
		p := fakeProxy(t.Context(), t, tc.answer, func(p *proxy) { p.hooks.Filter = gateway.NewFilter(&jsonError{}) })
		_, f := rawClient(t, p)
		tc.run(f)
		for {
			msg, err := f.Receive()
			if err != nil {
				break
			}
			_, row := msg.(*pgproto3.DataRow)
			require.False(t, row, "%s: no byte of the row reaches the client", name)
		}
		require.ErrorIs(t, p.serveErr(t), gateway.ErrFilterFailed, name)
	}
}

// answerStmt answers a statement described by desc with one row of vals.
func answerStmt(desc *pgproto3.RowDescription, vals ...[]byte) func(*pgproto3.Backend) {
	return func(b *pgproto3.Backend) {
		fakeLoop(b, func(msg pgproto3.FrontendMessage) {
			switch msg.(type) {
			case *pgproto3.Parse:
				b.Send(&pgproto3.ParseComplete{})
			case *pgproto3.Describe:
				b.Send(&pgproto3.ParameterDescription{ParameterOIDs: []uint32{oidText}})
				b.Send(desc)
			case *pgproto3.Bind:
				b.Send(&pgproto3.BindComplete{})
			case *pgproto3.Execute:
				b.Send(&pgproto3.DataRow{Values: vals})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			case *pgproto3.Sync:
				b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				_ = b.Flush()
			}
		})
	}
}

// field is a column name of type oid.
func field(name string, oid uint32) pgproto3.FieldDescription {
	return pgproto3.FieldDescription{Name: []byte(name), DataTypeOID: oid, DataTypeSize: -1, TypeModifier: -1}
}

// stmtRows prepares a statement on f and returns the rows of its Execute
// after bind.
func stmtRows(t *testing.T, f *pgproto3.Frontend, bind *pgproto3.Bind) [][][]byte {
	t.Helper()
	rowsOf(t, f, prepared("s", "select 1")...)
	return rowsOf(t, f, bind, &pgproto3.Execute{}, &pgproto3.Sync{})
}

// A Bind over maxParsed streams unread, so its result formats are unknown:
// a value that is not text-like becomes NULL (the binary int8 is never read
// as text), a text cell is filtered.
func TestPGCellsUnreadBind(t *testing.T) {
	pan := binary.BigEndian.AppendUint64(nil, 4111111111111111)
	answer := answerStmt(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{field("n", oidInt8), field("card", oidText)}}, pan, []byte(testPAN))
	big := &pgproto3.Bind{PreparedStatement: "s", Parameters: [][]byte{bytes.Repeat([]byte("x"), maxParsed)}, ResultFormatCodes: []int16{1, 0}}
	_, plain := rawClient(t, fakeProxy(t.Context(), t, answer))
	require.Equal(t, [][][]byte{{pan, []byte(testPAN)}}, stmtRows(t, plain, big), "positive control")
	_, f := rawClient(t, fakeProxy(t.Context(), t, answer, withFilter(&panFilter{})))
	require.Equal(t, [][][]byte{{nil, []byte("[pan]")}}, stmtRows(t, f, big))
}

// A binary jsonb of a version the gateway cannot read becomes NULL; one of
// version 1 is filtered as a document after its version byte.
func TestPGJSONBVersion(t *testing.T) {
	desc := &pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{field("b", oidJSONB)}}
	bind := &pgproto3.Bind{PreparedStatement: "s", ResultFormatCodes: []int16{1}}
	doc := []byte(`{"card":"` + testPAN + `"}`)
	_, f := rawClient(t, fakeProxy(t.Context(), t, answerStmt(desc, append([]byte{1}, doc...)), withFilter(&panFilter{})))
	require.Equal(t, [][][]byte{{[]byte("\x01" + `{"card":"[pan]"}`)}}, stmtRows(t, f, bind), "positive control")
	_, f = rawClient(t, fakeProxy(t.Context(), t, answerStmt(desc, append([]byte{2}, doc...)), withFilter(&panFilter{})))
	require.Equal(t, [][][]byte{{nil}}, stmtRows(t, f, bind))
}
