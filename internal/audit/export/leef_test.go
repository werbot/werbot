package export

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubClassify classifies every event as an Authorize Session assignment.
func stubClassify(Native) (string, int, int, error) { return "authorize_session", 3003, 1, nil }

// leefAttrs splits the attributes after the header of a LEEF 2.0 line with
// the TAB delimiter.
func leefAttrs(t *testing.T, s string) map[string]string {
	t.Helper()
	_, attrs, ok := strings.Cut(s, "|x09|")
	require.True(t, ok, s)
	out := map[string]string{}
	for _, kv := range strings.Split(attrs, "\t") {
		k, v, ok := strings.Cut(kv, "=")
		require.True(t, ok, "attribute %q of %q", kv, s)
		out[k] = v
	}
	return out
}

func TestFormatLEEF(t *testing.T) {
	sess := uuid.MustParse("01900000-0000-7000-8000-0000000000dd")
	n := testNative("session.deny")
	n.Time = time.Date(2026, 11, 14, 10, 0, 0, 123e6, time.UTC)
	n.Target = NativeTarget{Type: "session", ID: sess.String(), Name: "ssh", ResourceType: "ssh"}
	n.SessionID = &sess
	n.Data = map[string]any{"reason": "denied"}

	r, err := FormatLEEF("1.0.0", stubClassify)(n, &Chain{UID: "sink"})
	require.NoError(t, err)
	s := string(r.Body)
	assert.Equal(t, "LEEF:2.0|Werbot|Werbot|1.0.0|3003-1|x09|devTime=1794650400123\tcat=authorize_session\tsev=5\teventId="+n.ID.String()+
		"\taction=session.deny\twerbotCategory=sessions\torgId="+n.OrgID.String()+"\tusrName=alice\tsrc=10.0.0.1\tresource=ssh\ttargetType=session"+
		"\ttargetId="+sess.String()+"\tsessionId="+sess.String()+"\tdecision=deny\tmsg={\"reason\":\"denied\"}", s)
	assert.Equal(t, "authorize_session", r.Class)
	assert.Equal(t, SeverityOf(n), r.Severity)
	assert.Equal(t, n.ID, r.ID)
	assert.Equal(t, n.Time, r.Time)

	r, err = FormatLEEF("1.0|x\\y", stubClassify)(n, nil)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(r.Body), `LEEF:2.0|Werbot|Werbot|1.0\|x\\y|3003-1|x09|devTime=`), "header escapes | and \\: %s", r.Body)

	n.Actor.Login, n.IP, n.Actor.Agent = "", "", "claude"
	n.Data = map[string]any{"cmd": "a\tb\r\nc"}
	attrs := leefAttrs(t, string(must(FormatLEEF("1.0.0", stubClassify)(n, nil)).Body))
	assert.NotContains(t, attrs, "usrName", "empty values are left out")
	assert.NotContains(t, attrs, "src")
	assert.Equal(t, "claude", attrs["agent"])
	assert.Equal(t, `{"cmd":"a\tb\r\nc"}`, attrs["msg"], "JSON escapes control characters of data")

	n.Data = nil
	n.Query = &NativeQuery{T: n.Time.Add(-time.Second), Kind: "query", Text: "a\tb\rc\nd" + strings.Repeat("é", 5000), Decision: "allow"}
	attrs = leefAttrs(t, string(must(FormatLEEF("1.0.0", stubClassify)(n, nil)).Body))
	assert.True(t, strings.HasPrefix(attrs["msg"], "a b c d"), "TAB, CR and LF of values become spaces")
	assert.Equal(t, 1023, len([]rune(attrs["msg"])), "msg is cut to 1023 characters")
	assert.Equal(t, "1794650399123", attrs["devTime"], "a query event's time is when it ran")
	assert.Equal(t, "allow", attrs["decision"])
}

func TestLEEFSeverity(t *testing.T) {
	for ocsf, want := range map[int]int{1: 1, 2: 3, 3: 5, 4: 7, 5: 9, 6: 10} {
		assert.Equal(t, want, leefSeverity[ocsf], "OCSF %d", ocsf)
	}
	finding := testNative("export.gap")
	assert.Equal(t, "7", leefAttrs(t, string(must(FormatLEEF("1", stubClassify)(finding, nil)).Body))["sev"])
}

func TestFormatLEEFClassifyError(t *testing.T) {
	boom := errors.New("boom")
	_, err := FormatLEEF("1.0.0", func(Native) (string, int, int, error) { return "", 0, 0, boom })(testNative("x"), nil)
	assert.ErrorIs(t, err, boom)
}

// must is r of a format that must not fail.
func must(r Record, err error) Record {
	if err != nil {
		panic(err)
	}
	return r
}
