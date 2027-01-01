package recorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
)

const (
	reportsDir = "reports"
	reportExt  = ".json"
	// maxReportFailures is how many consecutive retries of a report may fail
	// (the server reachable, not refusing) before it moves to rejected/: a
	// report that never goes through must not hold back the later ones nor
	// keep its bytes in Total.
	maxReportFailures = 10
)

// report is a reports/<seq>.json: a module call without an answer.
type report struct {
	Method  string `json:"method"`
	Payload []byte `json:"payload"`
}

// spooledReport is a report file waiting for delivery.
type spooledReport struct {
	name string
	size int64
}

// Report spools the module call method(payload): it is delivered once, in
// Report order, before the session ends of the same round. An error means it
// is not stored.
func (s *Spool) Report(method string, payload []byte) error {
	b, err := json.Marshal(report{Method: method, Payload: payload})
	if err != nil {
		return err
	}
	s.mu.Lock()
	name, first := path.Join(reportsDir, fmt.Sprintf("%016d%s", s.reportSeq, reportExt)), len(s.reports) == 0
	s.reportSeq++ // reports written at once: any order; a later one has a later seq
	s.mu.Unlock()
	err = s.onDisk(func() error {
		if first {
			if err := s.mkdirReports(); err != nil {
				return err
			}
		}
		return s.create(name, b)
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports = append(s.reports, spooledReport{name: name, size: int64(len(b))})
	s.addTotal(int64(len(b)))
	s.notify()
	select {
	case s.reported <- struct{}{}:
	default:
	}
	return nil
}

// mkdirReports creates reports/ durably: its entry in the spool directory is synced.
func (s *Spool) mkdirReports() error {
	if err := s.root.MkdirAll(reportsDir, 0o700); err != nil {
		return err
	}
	return s.syncDir(".")
}

// restoreReports takes up the reports an earlier process left, by seq. An
// unreadable reports/ is logged: it must not stop the gateway, and later
// Reports fail on it.
func (s *Spool) restoreReports() {
	entries, err := fs.ReadDir(s.root.FS(), reportsDir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.Error("spool: reports unreadable", "error", err)
		}
		return
	}
	for _, e := range entries { // sorted by name: by seq
		seq, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), reportExt), 10, 64)
		info, ierr := e.Info()
		if e.IsDir() || !strings.HasSuffix(e.Name(), reportExt) || err != nil || ierr != nil {
			continue // a temp file of an interrupted write
		}
		s.reports = append(s.reports, spooledReport{name: path.Join(reportsDir, e.Name()), size: info.Size()})
		s.reportSeq = max(s.reportSeq, seq+1)
		s.addTotal(info.Size())
	}
}

// sendReports delivers the reports in order through ModuleCall. A refused
// report, and one failing maxReportFailures times in a row, moves to
// rejected/reports; any other failure stops the delivery and is returned,
// the report staying first in line. count is false for a try between two
// chunks: many of them fit in a short server fault, so they do not count.
func (s *Spool) sendReports(ctx context.Context, count bool) error {
	for {
		s.mu.Lock()
		if len(s.reports) == 0 {
			s.mu.Unlock()
			return nil
		}
		r := s.reports[0]
		s.mu.Unlock()
		method, err := s.sendReport(ctx, r)
		switch {
		case err == nil:
			s.answered()
			s.reportDone(r)
		case refused(err) || connect.CodeOf(err) == connect.CodeUnimplemented:
			s.rejectReport(r, method, err)
		case unreachable(err):
			return err
		default:
			if !count {
				return err
			}
			if s.reportFails++; s.reportFails < maxReportFailures {
				return err
			}
			s.rejectReport(r, method, err)
		}
	}
}

// sendReport sends the report r and returns its method ("unknown" for an
// unreadable file, which is errUnreadable).
func (s *Spool) sendReport(ctx context.Context, r spooledReport) (string, error) {
	rep := report{Method: "unknown"}
	if err := s.readJSON(r.name, &rep); err != nil {
		return rep.Method, fmt.Errorf("%w: %w", errUnreadable, err)
	}
	_, err := s.up.ModuleCall(ctx, rep.Method, rep.Payload)
	return rep.Method, err
}

// dropReport takes r out of the queue; s.mu is held.
func (s *Spool) dropReport(r spooledReport) {
	s.reports = slices.DeleteFunc(s.reports, func(x spooledReport) bool { return x.name == r.name })
	s.reportFails = 0
	s.addTotal(-r.size)
}

// reportDone removes the delivered report r.
func (s *Spool) reportDone(r spooledReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropReport(r)
	if err := s.root.Remove(r.name); err != nil {
		s.log.Warn("spool: remove delivered report", "file", r.name, "error", err)
	}
}

// rejectReport moves the report r of method, refused by the server,
// unreadable or failing too often (err), to rejected/reports and counts it.
// The log names the method, never the payload.
func (s *Spool) rejectReport(r spooledReport, method string, cause error) {
	s.log.Error("spool: report rejected, moved to "+path.Join(rejectedDir, reportsDir), "method", method, "error", cause)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropReport(r)
	dir := path.Join(rejectedDir, reportsDir)
	dst := path.Join(dir, path.Base(r.name))
	if _, err := s.root.Lstat(dst); err == nil { // a report of an earlier spool with this seq
		dst = strings.TrimSuffix(dst, reportExt) + "." + strconv.FormatInt(time.Now().UnixNano(), 10) + reportExt
	}
	err := s.root.MkdirAll(dir, 0o700)
	if err == nil {
		err = s.root.Rename(r.name, dst)
	}
	if err != nil {
		s.log.Warn("spool: move refused report", "file", r.name, "error", err)
	}
	if s.opts.Metrics != nil {
		s.opts.Metrics.Counter("werbot_gateway_reports_rejected_total", "Module reports the server refused or that failed too often, by method.", "method", method).Inc()
	}
}
