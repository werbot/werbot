package pgconnector

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// testPAN is a published card-network test number (Ruling C29).
const testPAN = "4111111111111111"

// panFilter is a session filter that masks testPAN in every cell ("[pan]")
// and records the columns it was asked about.
type panFilter struct {
	mu   sync.Mutex
	cols []string
}

func (*panFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }

// JSON masks testPAN in a document.
func (*panFilter) JSON(v []byte) ([]byte, error) {
	return bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]")), nil
}

func (f *panFilter) Cell(col string, v []byte) []byte {
	f.mu.Lock()
	f.cols = append(f.cols, col)
	f.mu.Unlock()
	if bytes.Contains(v, []byte(testPAN)) {
		return bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]"))
	}
	return v
}

func (f *panFilter) columns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cols)
}

// withFilter serves the sessions under the output filter of sf.
func withFilter(sf *panFilter) func(*proxy) {
	return func(p *proxy) { p.hooks.Filter = gateway.NewFilter(sf) }
}

// pgSessions are a raw client of the test database straight through the
// connector and one through it under a panFilter.
func pgSessions(t *testing.T) (plain, filtered *pgproto3.Frontend, sf *panFilter) {
	t.Helper()
	cfg, secret := realPG(t)
	sf = &panFilter{}
	_, plain = rawLogin(t, serveProxy(t.Context(), t, testResource(t, cfg), secret), cfg.GetDatabase())
	_, filtered = rawLogin(t, serveProxy(t.Context(), t, testResource(t, cfg), secret, withFilter(sf)), cfg.GetDatabase())
	return plain, filtered, sf
}

// rowsOf sends msgs and returns the values of the DataRows up to the
// ReadyForQuery; an error fails the test.
func rowsOf(t *testing.T, f *pgproto3.Frontend, msgs ...pgproto3.FrontendMessage) [][][]byte {
	t.Helper()
	send(t, f, msgs...)
	var rows [][][]byte
	for {
		msg, err := f.Receive()
		require.NoError(t, err)
		switch m := msg.(type) {
		case *pgproto3.DataRow:
			row := make([][]byte, len(m.Values))
			for i, v := range m.Values {
				row[i] = bytes.Clone(v)
			}
			rows = append(rows, row)
		case *pgproto3.ErrorResponse:
			t.Fatalf("error %s %s", m.Code, m.Message)
		case *pgproto3.ReadyForQuery:
			return rows
		}
	}
}

// query is a simple query of sql.
func query(sql string) []pgproto3.FrontendMessage {
	return []pgproto3.FrontendMessage{&pgproto3.Query{String: sql}}
}

// prepared parses sql as name and describes it.
func prepared(name, sql string) []pgproto3.FrontendMessage {
	return []pgproto3.FrontendMessage{&pgproto3.Parse{Name: name, Query: sql}, &pgproto3.Describe{ObjectType: 'S', Name: name}, &pgproto3.Sync{}}
}

// execute binds name with result formats and executes it, describing the
// portal first when describe.
func execute(name string, describe bool, formats ...int16) []pgproto3.FrontendMessage {
	msgs := []pgproto3.FrontendMessage{&pgproto3.Bind{PreparedStatement: name, ResultFormatCodes: formats}}
	if describe {
		msgs = append(msgs, &pgproto3.Describe{ObjectType: 'P'})
	}
	return append(msgs, &pgproto3.Execute{}, &pgproto3.Sync{})
}

// A text cell is masked in place, others and NULL stay; the filter is
// asked under the column's name.
func TestPGCellsText(t *testing.T) {
	plain, filtered, sf := pgSessions(t)
	sql := "select 'bob' as name, '" + testPAN + "'::text as card, null::text as n"
	require.Equal(t, [][][]byte{{[]byte("bob"), []byte(testPAN), nil}}, rowsOf(t, plain, query(sql)...), "positive control")
	require.Equal(t, [][][]byte{{[]byte("bob"), []byte("[pan]"), nil}}, rowsOf(t, filtered, query(sql)...))
	require.Equal(t, []string{"name", "card"}, sf.columns(), "NULL never reaches the filter")
}

// In the extended protocol the formats come from Bind and the types from the
// described statement or portal: a binary int8 holding a PAN becomes NULL,
// a text is masked, with and without a Describe of the portal; as a simple
// query the int8's changed text becomes NULL too (Ruling T3-b).
func TestPGCellsExtended(t *testing.T) {
	plain, filtered, _ := pgSessions(t)
	sql := "select " + testPAN + "::int8 as n, '" + testPAN + "'::text as card"
	pan := binary.BigEndian.AppendUint64(nil, 4111111111111111)
	rowsOf(t, plain, prepared("s1", sql)...)
	require.Equal(t, [][][]byte{{pan, []byte(testPAN)}}, rowsOf(t, plain, execute("s1", false, 1)...), "positive control")
	rowsOf(t, filtered, prepared("s1", sql)...)
	masked := [][][]byte{{nil, []byte("[pan]")}}
	require.Equal(t, masked, rowsOf(t, filtered, execute("s1", false, 1)...), "statement described, all binary")
	require.Equal(t, masked, rowsOf(t, filtered, execute("s1", false, 1, 0)...), "again, per-column formats")
	require.Equal(t, masked, rowsOf(t, filtered, execute("s1", true, 1)...), "portal described")
	require.Equal(t, masked, rowsOf(t, filtered, query(sql)...), "simple query: text")
}

// A statement the client never described: a text cell that the filter
// changes becomes NULL, an unchanged one stays; a binary cell of an unknown
// type is never passed unchecked: NULL.
func TestPGCellsUndescribed(t *testing.T) {
	plain, filtered, _ := pgSessions(t)
	sql := "select 'bob' as name, '" + testPAN + "'::text as card"
	parse := []pgproto3.FrontendMessage{&pgproto3.Parse{Name: "u", Query: sql}, &pgproto3.Sync{}}
	rowsOf(t, plain, parse...)
	require.Equal(t, [][][]byte{{[]byte("bob"), []byte(testPAN)}}, rowsOf(t, plain, execute("u", false, 1)...), "positive control")
	rowsOf(t, filtered, parse...)
	require.Equal(t, [][][]byte{{[]byte("bob"), nil}}, rowsOf(t, filtered, execute("u", false)...))
	require.Equal(t, [][][]byte{{nil, nil}}, rowsOf(t, filtered, execute("u", false, 1)...))
}

// bytea: the text form \x<hex> is masked as its bytes; the binary form
// becomes NULL when changed.
func TestPGCellsBytea(t *testing.T) {
	plain, filtered, _ := pgSessions(t)
	sql := `select '\x` + hex.EncodeToString([]byte("card "+testPAN)) + `'::bytea as b`
	require.Equal(t, [][][]byte{{[]byte(`\x` + hex.EncodeToString([]byte("card "+testPAN)))}}, rowsOf(t, plain, query(sql)...), "positive control")
	require.Equal(t, [][][]byte{{[]byte(`\x` + hex.EncodeToString([]byte("card [pan]")))}}, rowsOf(t, filtered, query(sql)...))
	rowsOf(t, filtered, prepared("b", sql)...)
	require.Equal(t, [][][]byte{{nil}}, rowsOf(t, filtered, execute("b", false, 1)...))
}

// A binary numeric is checked as its decimal text: a PAN becomes NULL, 42
// passes as the database sent it.
func TestPGCellsNumericBinary(t *testing.T) {
	plain, filtered, _ := pgSessions(t)
	sql := "select " + testPAN + "::numeric as a, 42::numeric as b, -0.0500::numeric as c"
	rowsOf(t, plain, prepared("n", sql)...)
	want := rowsOf(t, plain, execute("n", false, 1)...)
	require.NotNil(t, want[0][0], "positive control")
	rowsOf(t, filtered, prepared("n", sql)...)
	require.Equal(t, [][][]byte{{nil, want[0][1], want[0][2]}}, rowsOf(t, filtered, execute("n", false, 1)...))
}

// Any other type goes to the filter as its raw bytes: a binary text[] whose
// bytes change becomes NULL, an unchanged uuid stays as it was.
func TestPGCellsOtherOIDs(t *testing.T) {
	plain, filtered, _ := pgSessions(t)
	sql := "select array['" + testPAN + "']::text[] as a, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid as u"
	rowsOf(t, plain, prepared("o", sql)...)
	want := rowsOf(t, plain, execute("o", false, 1)...)
	require.Contains(t, string(want[0][0]), testPAN, "positive control")
	rowsOf(t, filtered, prepared("o", sql)...)
	require.Equal(t, [][][]byte{{nil, want[0][1]}}, rowsOf(t, filtered, execute("o", false, 1)...))
}

// json and jsonb values go through Filter.JSON as documents, never Cell:
// in text, and a binary jsonb after its version byte.
func TestPGCellsJSON(t *testing.T) {
	plain, filtered, sf := pgSessions(t)
	sql := `select '{"card":"` + testPAN + `"}'::json as j, '{"card":"` + testPAN + `"}'::jsonb as b`
	require.Equal(t, [][][]byte{{[]byte(`{"card":"` + testPAN + `"}`), []byte(`{"card": "` + testPAN + `"}`)}},
		rowsOf(t, plain, query(sql)...), "positive control")
	require.Equal(t, [][][]byte{{[]byte(`{"card":"[pan]"}`), []byte(`{"card": "[pan]"}`)}}, rowsOf(t, filtered, query(sql)...))
	rowsOf(t, filtered, prepared("j", sql)...)
	require.Equal(t, [][][]byte{{[]byte(`{"card":"[pan]"}`), []byte("\x01" + `{"card": "[pan]"}`)}}, rowsOf(t, filtered, execute("j", false, 1)...))
	require.Empty(t, sf.columns(), "no json value goes to Cell")
}
