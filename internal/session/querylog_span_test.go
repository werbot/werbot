package session_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
)

// chunkRaw is recorder.MaxChunkRaw: the gateway cuts a line longer than a
// chunk into chunks of this size, so for these lines the chunks are the
// stream cut every chunkRaw bytes (internal/gateway/recorder/querylog.go).
const chunkRaw = 64 << 10

// cameAgo ends session $1 25 hours ago and gives its querylog.ingest jobs, which are
// inserted when their chunk comes, the age %s.
const cameAgo = `WITH came AS (UPDATE river_job SET created_at = now() - interval '%s' WHERE args->>'session_id' = $1::uuid::text)
	UPDATE session SET ended_at = now() - interval '25 hours', end_reason = 'gateway_lost' WHERE id = $1`

func queryLine(t float64, sql string) string {
	return fmt.Sprintf(`{"t":%g,"kind":"query","sql":%q}`+"\n", t, sql)
}

// A line of 100 KiB spanning two chunks is one query_event, written by the
// job of the chunk it starts in, which snoozes until the next chunk exists;
// the next chunk's job skips its continuation (Ruling G1).
func TestQuerylogIngestSpanningLine(t *testing.T) {
	long := strings.Repeat("x", 100<<10)
	stream := queryLine(1, "SELECT 1") + queryLine(2, long) + queryLine(3, "SELECT 3")
	want := []string{"SELECT 1", long[:session.MaxQueryText], "SELECT 3"}

	const endedLongAgo = "UPDATE session SET ended_at = now() - interval '25 hours', end_reason = 'gateway_lost' WHERE id = $1"
	for name, setup := range map[string]string{
		"continues into the next chunk": "",
		// The gateway was silent, the session went on, and its chunks come now.
		"continues into the next chunk, session ended long ago": endedLongAgo,
	} {
		t.Run(name, func(t *testing.T) {
			e := newIngestEnv(t)
			if setup != "" {
				e.exec(t, setup, e.sid)
			}
			e.chunk(t, stream[:chunkRaw])
			e.start(t)
			first := e.waitJob(t, 0, "scheduled")
			assert.Empty(t, e.texts(t), "the job of chunk 0 snoozes whole")

			e.chunk(t, stream[chunkRaw:])
			e.waitJob(t, 1, "completed")
			assert.Equal(t, []string{"SELECT 3"}, e.texts(t), "chunk 1 skips the continuation")
			_, err := e.client.JobRetry(t.Context(), first) // instead of waiting out the snooze
			require.NoError(t, err)
			e.waitJob(t, 0, "completed")
			assert.Equal(t, want, e.texts(t))
			assert.NotContains(t, e.logs.String(), "skipped", "a continuation is not a bad line")
		})
	}

	t.Run("starts a chunk", func(t *testing.T) {
		e := newIngestEnv(t)
		head := len(queryLine(1, "SELECT 1"))
		for _, c := range []string{stream[:head], stream[head : head+chunkRaw], stream[head+chunkRaw:]} {
			e.chunk(t, c)
		}
		e.start(t)
		for i := range 3 {
			e.waitJob(t, i, "completed")
		}
		assert.Equal(t, want, e.texts(t))
		assert.NotContains(t, e.logs.String(), "skipped")
	})

	// The next chunk is missing: the job snoozes until the recording is
	// finished, or the session ended and the chunk came 24 h ago, then drops the
	// fragment (Ruling T4-c).
	for name, tc := range map[string]struct {
		setup string // SQL on the session or recording of $1
		state string
	}{
		"ended under 24h":                   {"UPDATE session SET ended_at = now() - interval '23 hours', end_reason = 'closed' WHERE id = $1", "scheduled"},
		"ended 24h ago, chunk came now":     {endedLongAgo, "scheduled"},
		"ended 24h ago, chunk came 23h ago": {fmt.Sprintf(cameAgo, "23 hours"), "scheduled"},
		"ended and chunk came 24h ago":      {fmt.Sprintf(cameAgo, "24 hours"), "completed"},
		"recording finished":                {"UPDATE recording SET final_hash = last_hash WHERE session_id = $1", "completed"},
	} {
		t.Run("next chunk missing, "+name, func(t *testing.T) {
			e := newIngestEnv(t)
			e.chunk(t, stream[:chunkRaw])
			_, err := e.sys.Exec(t.Context(), tc.setup, e.sid)
			require.NoError(t, err)
			e.start(t)
			e.waitJob(t, 0, tc.state)
			if tc.state == "scheduled" {
				assert.Empty(t, e.texts(t))
				assert.NotContains(t, e.logs.String(), "querylog line lost")
				return
			}
			assert.Equal(t, []string{"SELECT 1"}, e.texts(t), "the fragment is dropped, no row")
			assert.Contains(t, e.logs.String(), "querylog line lost")
		})
	}
}

// ingestChunks ingests chunks into a new ingestEnv, works every job and
// returns the env.
func ingestChunks(t *testing.T, chunks ...string) *ingestEnv {
	t.Helper()
	e := newIngestEnv(t)
	for _, c := range chunks {
		e.chunk(t, c)
	}
	e.start(t)
	for i := range e.seq {
		e.waitJob(t, i, "completed")
	}
	return e
}

// cut splits s into chunks of chunkRaw bytes.
func cut(s string) (chunks []string) {
	for i := 0; i < len(s); i += chunkRaw {
		chunks = append(chunks, s[i:min(i+chunkRaw, len(s))])
	}
	return chunks
}

// A line longer than the reassembly cap still yields its one row, built from
// the leading fields of its head and marked in error; the rest is read and
// discarded (Rulings T4-d, T4-e).
func TestQuerylogIngestOversizedLine(t *testing.T) {
	escaped := func(n int) string { // n bytes json.Marshal escapes six-fold
		b, err := json.Marshal(strings.Repeat("<", n))
		require.NoError(t, err)
		return string(b)
	}
	first, last := queryLine(1, "SELECT 1"), queryLine(3, "SELECT 3")
	row := func(e *ingestEnv, text string) (r [4]any) {
		var kind, errText string
		var classes, tables []string
		require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT kind, classes, tables, error FROM query_event WHERE text = $1",
			text).Scan(&kind, &classes, &tables, &errText))
		return [4]any{kind, classes, tables, errText}
	}

	t.Run("tables padded", func(t *testing.T) {
		tables := "[" + strings.Repeat(escaped(1500)+",", 399) + escaped(1500) + "]"
		huge := `{"t":2,"kind":"execute","sql":"DELETE FROM users","db":"app","tables":` + tables + `,"decision":"deny"}` + "\n"
		require.Greater(t, len(huge), 3<<20)
		e := ingestChunks(t, cut(first+huge+last)...)
		assert.Equal(t, []string{"SELECT 1", "DELETE FROM users", "SELECT 3"}, e.texts(t))
		assert.Equal(t, [4]any{"execute", []string{}, []string{}, "querylog line truncated"}, row(e, "DELETE FROM users"),
			"the cut tables list and what follows it are left out; the row says so")
	})

	t.Run("statement padded, starts a chunk", func(t *testing.T) {
		huge := `{"t":2,"kind":"parse","sql":"DROP TABLE users","statement":` + escaped(200<<10) +
			`,"classes":["destructive"],"decision":"allow"}` + "\n"
		require.Greater(t, len(huge), 1<<20)
		e := ingestChunks(t, append([]string{first}, cut(huge+last)...)...)
		assert.Equal(t, []string{"SELECT 1", "DROP TABLE users", "SELECT 3"}, e.texts(t))
		assert.Equal(t, [4]any{"parse", []string{}, []string{}, "querylog line truncated"}, row(e, "DROP TABLE users"))
		assert.NotContains(t, e.logs.String(), "skipped")
	})
}

// A continuation chunk can start with `{"` — an agent string ending in "{"
// cut before it — but never with `{"t":`; it stays a continuation.
func TestQuerylogIngestContinuationLooksLikeLine(t *testing.T) {
	first, last := queryLine(1, "SELECT 1"), queryLine(3, "SELECT 3")
	head := `{"t":2,"kind":"query","sql":"`
	pad := strings.Repeat("x", 2*chunkRaw-len(first)-len(head))
	stream := first + head + pad + `{","db":"app"}` + "\n" + last
	chunks := cut(stream)
	require.True(t, strings.HasPrefix(chunks[2], `{"`), "chunk 2 starts inside the line with {\"")

	e := ingestChunks(t, chunks...)
	assert.Equal(t, []string{"SELECT 1", pad[:session.MaxQueryText], "SELECT 3"}, e.texts(t))
	assert.NotContains(t, e.logs.String(), "skipped", "the continuation is not parsed as a line")
}
