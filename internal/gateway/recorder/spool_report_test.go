package recorder_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// reportMarker is in every refused payload; no log line may carry it.
const reportMarker = "pw-marker-report"

// ModuleCall of the plain fakeUploader: its spools hold no reports.
func (*fakeUploader) ModuleCall(context.Context, string, []byte) ([]byte, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("no reports"))
}

// reporter is a fakeUploader that also delivers reports: a report fails
// like every call, or with the code code answers for its payload; tries
// counts the attempts that reached it, by payload.
type reporter struct {
	*fakeUploader
	mu    sync.Mutex
	code  func(payload string) connect.Code
	tries map[string]int
}

func newReporter() *reporter {
	return &reporter{fakeUploader: &fakeUploader{}, tries: map[string]int{}}
}

func (u *reporter) ModuleCall(_ context.Context, method string, req []byte) ([]byte, error) {
	if err := u.fail(); err != nil {
		return nil, err
	}
	u.mu.Lock()
	u.tries[string(req)]++
	code := connect.Code(0)
	if u.code != nil {
		code = u.code(string(req))
	}
	u.mu.Unlock()
	if code != 0 {
		return nil, connect.NewError(code, errors.New("report"))
	}
	u.note(fmt.Sprintf("report %s %s", method, req))
	return nil, nil
}

func (u *reporter) setCode(fn func(payload string) connect.Code) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.code = fn
}

func (u *reporter) triesOf(payload string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.tries[payload]
}

// logBuffer is a log sink safe for concurrent use.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// reportFiles lists dir/reports.
func reportFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "reports"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestSpoolReportsSurviveRestart: reports wait on disk while the server is
// down, count in Total, survive a restart and are delivered in Report
// order, a report written after the restart last; delivered files go.
func TestSpoolReportsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	up := newReporter()
	up.down.Store(true)
	sp := openSpool(t, dir, up, 0)
	require.NoError(t, sp.Report("dyncreds.drop", []byte("a")))
	require.NoError(t, sp.Report("dyncreds.drop", []byte("b")))
	require.Len(t, reportFiles(t, dir), 2)
	total := sp.Total()
	require.Positive(t, total)
	require.NoError(t, sp.Shutdown())
	require.Error(t, sp.Report("dyncreds.drop", []byte("x")), "a shut down spool writes nothing")

	again := openSpool(t, dir, up, 0)
	require.Equal(t, total, again.Total(), "restored reports count")
	require.NoError(t, again.Report("dyncreds.drop", []byte("c")))
	runSpool(t, again)
	calls := up.calls.Load()
	require.Eventually(t, func() bool { return up.calls.Load() >= calls+2 }, 5*time.Second, time.Millisecond, "two failed passes")
	require.Len(t, reportFiles(t, dir), 3, "kept while the server is down")

	up.down.Store(false)
	want := []string{"report dyncreds.drop a", "report dyncreds.drop b", "report dyncreds.drop c"}
	require.Eventually(t, func() bool { return slices.Equal(up.journal(), want) }, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return len(reportFiles(t, dir)) == 0 }, 5*time.Second, 5*time.Millisecond)
	require.Zero(t, again.Total())
}

// TestSpoolReportsBeforeEnds: a pass sends the reports first, then the
// session ends and the chunks.
func TestSpoolReportsBeforeEnds(t *testing.T) {
	up := newReporter()
	sp := openSpool(t, t.TempDir(), up, 0)
	id := uuid.New()
	_, _ = appendN(t, sp, id, 1)
	require.NoError(t, sp.End(id, "closed", nil, nil))
	require.NoError(t, sp.Close(id))
	require.NoError(t, sp.Report("dyncreds.drop", []byte("a")))
	runSpool(t, sp)
	finish := fmt.Sprintf("finish %s 1", id)
	require.Eventually(t, func() bool { return up.count(finish) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, "report dyncreds.drop a", up.journal()[0])
}

// TestSpoolReportRejected: a report the server refuses moves to
// rejected/reports, is counted by method and no longer counts in Total;
// the next report is delivered; the log names the method, never the
// payload. A failing report that a retry may fix stays first in line and
// does not hold back session ends.
func TestSpoolReportRejected(t *testing.T) {
	dir := t.TempDir()
	up := newReporter()
	bad, gone, later := "bad-"+reportMarker, "gone-"+reportMarker, "later-"+reportMarker
	up.setCode(func(p string) connect.Code {
		return map[string]connect.Code{bad: connect.CodeInvalidArgument, gone: connect.CodeUnimplemented, later: connect.CodeInternal}[p]
	})
	reg := metrics.NewRegistry()
	var logs logBuffer
	sp, err := recorder.OpenSpool(dir, up, recorder.SpoolOptions{RetryMin: 10 * time.Millisecond, RetryMax: 50 * time.Millisecond, Metrics: reg},
		slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)
	require.NoError(t, sp.Report("dyncreds.drop", []byte(bad)))
	require.NoError(t, sp.Report("rotation.result", []byte(gone)))
	require.NoError(t, sp.Report("dyncreds.drop", []byte("ok")))
	runSpool(t, sp)
	require.Eventually(t, func() bool { return up.count("report dyncreds.drop ok") == 1 }, 5*time.Second, 5*time.Millisecond)
	rejected, err := os.ReadDir(filepath.Join(dir, "rejected", "reports"))
	require.NoError(t, err)
	assert.Len(t, rejected, 2)
	assert.Empty(t, reportFiles(t, dir))
	assert.Zero(t, sp.Total())
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Contains(t, rec.Body.String(), `werbot_gateway_reports_rejected_total{method="dyncreds.drop"} 1`)
	assert.Contains(t, rec.Body.String(), `werbot_gateway_reports_rejected_total{method="rotation.result"} 1`)
	assert.Contains(t, logs.String(), "method=rotation.result", "positive control: the refusal is logged")

	require.NoError(t, sp.Report("dyncreds.drop", []byte(later)))
	require.NoError(t, sp.Report("dyncreds.drop", []byte("next")))
	id := uuid.New()
	require.NoError(t, sp.End(id, "closed", nil, nil))
	end := fmt.Sprintf("end %s closed", id)
	require.Eventually(t, func() bool { return up.count(end) == 1 }, 5*time.Second, 5*time.Millisecond, "ends go on")
	require.Eventually(t, func() bool { return up.triesOf(later) >= 2 }, 5*time.Second, time.Millisecond, "a retried failure")
	assert.Zero(t, up.count("report dyncreds.drop next"), "order kept behind the failing report")
	assert.Len(t, reportFiles(t, dir), 2)

	up.setCode(nil)
	require.Eventually(t, func() bool { return up.count("report dyncreds.drop next") == 1 }, 5*time.Second, 5*time.Millisecond)
	j := up.journal()
	assert.Less(t, slices.Index(j, "report dyncreds.drop "+later), slices.Index(j, "report dyncreds.drop next"))
	assert.NotContains(t, logs.String(), reportMarker)
}

// TestSpoolReportStuck: a report that keeps failing moves to
// rejected/reports after 10 consecutive failed attempts, so later reports
// go on and Total shrinks; the next report starts from zero; attempts while
// the server is unreachable do not count.
func TestSpoolReportStuck(t *testing.T) {
	dir := t.TempDir()
	up := newReporter()
	up.setCode(func(p string) connect.Code {
		return map[string]connect.Code{"stuck": connect.CodeInternal, "stuck2": connect.CodeInternal}[p]
	})
	up.down.Store(true)
	sp := openSpool(t, dir, up, 0)
	require.NoError(t, sp.Report("dyncreds.drop", []byte("stuck")))
	require.NoError(t, sp.Report("dyncreds.drop", []byte("stuck2")))
	require.NoError(t, sp.Report("dyncreds.drop", []byte("next")))
	runSpool(t, sp)
	require.Eventually(t, func() bool { return up.calls.Load() >= 12 }, 5*time.Second, time.Millisecond)
	require.Len(t, reportFiles(t, dir), 3, "an unreachable server rejects nothing")

	up.down.Store(false)
	require.Eventually(t, func() bool { return up.count("report dyncreds.drop next") == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, 10, up.triesOf("stuck"), "10 failed attempts")
	assert.Equal(t, 10, up.triesOf("stuck2"), "counted from zero again")
	assert.FileExists(t, filepath.Join(dir, "rejected", "reports", "0000000000000000.json"))
	assert.FileExists(t, filepath.Join(dir, "rejected", "reports", "0000000000000001.json"))
	assert.Empty(t, reportFiles(t, dir))
	assert.Zero(t, sp.Total())
}

// An unreadable report left by an earlier process moves aside and does not
// hold back the next one; a temp file of an interrupted write is skipped.
func TestSpoolReportUnreadable(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "reports"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "reports", "0000000000000004.json"), []byte("{broken"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "reports", "0000000000000005.json.tmp"), []byte("{}"), 0o600))
	up := newReporter()
	sp := openSpool(t, dir, up, 0)
	require.EqualValues(t, len("{broken"), sp.Total(), "the temp file does not count")
	require.NoError(t, sp.Report("dyncreds.drop", []byte("a")))
	require.Contains(t, reportFiles(t, dir), "0000000000000005.json", "seq goes on after the restored reports")
	runSpool(t, sp)
	require.Eventually(t, func() bool { return up.count("report dyncreds.drop a") == 1 }, 5*time.Second, 5*time.Millisecond)
	require.FileExists(t, filepath.Join(dir, "rejected", "reports", "0000000000000004.json"))
}
