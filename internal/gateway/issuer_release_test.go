package gateway

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// requireReleasedFirst checks that a and b released s once each, b first,
// before s's end (reason) reached the server.
func requireReleasedFirst(t *testing.T, e *pipeEnv, id uuid.UUID, reason string) {
	t.Helper()
	require.Eventually(t, func() bool { return len(e.f.endsOf(id)) == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, []string{reason}, e.f.endsOf(id))
	e.f.with(func(f *fakeControl) {
		var got []string
		for _, ev := range f.events {
			if ev == "release:a" || ev == "release:b" || ev == "end:"+reason {
				got = append(got, ev)
			}
		}
		require.Equal(t, []string{"release:b", "release:a", "end:" + reason}, got, "released once, last first, before the end")
	})
}

// TestReleaseOnEveryEnd: every way a session ends releases its issued
// credentials exactly once, last first, before EndSession.
func TestReleaseOnEveryEnd(t *testing.T) {
	blocker, _ := LookupConnector("blocker")
	panicky, _ := LookupConnector("panicky")
	for name, tc := range map[string]struct {
		reason string
		end    func(t *testing.T, e *pipeEnv, s *Session)
	}{
		"closed by the client": {"closed", func(t *testing.T, e *pipeEnv, s *Session) {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); _ = e.p.Run(ctx, s, blocker) }()
			synctest.Wait()
			cancel() // the client left: the releases still get a live context
			<-done
		}},
		"terminated": {"terminated", func(t *testing.T, e *pipeEnv, s *Session) {
			done := e.runBlocker(t, s)
			synctest.Wait()
			e.p.active.Terminate(s.ID, "terminated")
			<-done
		}},
		"max duration": {"max_duration", func(t *testing.T, e *pipeEnv, s *Session) {
			e.p.cfg.MaxDuration = time.Minute
			startSweeper(t, e.p)
			done := e.runBlocker(t, s)
			time.Sleep(2 * time.Minute)
			<-done
		}},
		"connector panic": {"internal_error", func(t *testing.T, e *pipeEnv, s *Session) {
			require.Error(t, e.p.Run(t.Context(), s, panicky))
		}},
		"drain": {"gateway_shutdown", func(t *testing.T, e *pipeEnv, s *Session) {
			go func() { _ = e.p.Run(t.Context(), s, blocker) }()
			synctest.Wait()
			e.p.drain(0)
		}},
		"front failure after Open": {"error", func(_ *testing.T, e *pipeEnv, s *Session) { e.p.abort(s) }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := issuing(t)
				a, b := dynIssuer("a", "fake", "blocker", "panicky"), dynIssuer("b", "fake", "blocker", "panicky")
				a.f, b.f = e.f, e.f
				a.ended = func(id uuid.UUID) bool {
					return slices.Contains(e.p.spool.PendingEnds(), id) || len(e.f.endsOf(id)) > 0
				}
				b.ended = a.ended
				e.p.cfg.Runtime.AddIssuer(a.issuer())
				e.p.cfg.Runtime.AddIssuer(b.issuer())
				resource := map[string]string{"internal_error": "panicky"}[tc.reason]
				if resource == "" {
					resource = "blocker"
				}
				s := e.open(t, resource, KindTerminal)
				tc.end(t, e, s)
				synctest.Wait()
				requireReleasedFirst(t, e, s.ID, tc.reason)
			})
		})
	}
}

// TestIssueChainReleasesOnFailure: when a later issuer fails, what the
// earlier ones issued is released once and the failed one has nothing to
// release.
func TestIssueChainReleasesOnFailure(t *testing.T) {
	a, b := dynIssuer("a", "fake"), dynIssuer("b", "fake")
	b.err = errors.New("no admin")
	e := issuing(t, a, b)
	a.f = e.f
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrIssue)
	require.Eventually(t, func() bool { return endReasonsAll(e.f, "error") == 1 }, 5*time.Second, time.Millisecond)
	_, releases := a.calls()
	require.Equal(t, 1, releases)
	issues, releases := b.calls()
	require.Equal(t, 1, issues)
	require.Zero(t, releases)
	e.f.with(func(f *fakeControl) {
		require.Less(t, slices.Index(f.events, "release:a"), slices.Index(f.events, "end:error"), "released before the end")
	})
}

// TestReleasePanicCounted: a release that panics is counted; the others
// still run and the session ends.
func TestReleasePanicCounted(t *testing.T) {
	a, b := dynIssuer("a", "fake"), dynIssuer("b", "fake")
	b.release = func(context.Context) error { panic("drop role") }
	e := issuing(t, a, b)
	s := e.open(t, "fake", KindTerminal)
	e.p.abort(s)
	_, releases := a.calls()
	require.Equal(t, 1, releases)
	require.Contains(t, e.metrics(t), `werbot_gateway_credential_errors_total{feature="b",op="release"} 1`)
	requireEnds(t, e.f, s.ID, "error")
}

// TestReleaseTimeoutBounded: a release that waits for its context is cut
// after ReleaseTimeout and counted; the end still goes to the server.
func TestReleaseTimeoutBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := dynIssuer("dynamic_db_users", "fake")
		var waited time.Duration
		hang.release = func(ctx context.Context) error {
			start := time.Now()
			<-ctx.Done()
			waited = time.Since(start)
			return ctx.Err()
		}
		e := issuing(t, hang)
		s := e.open(t, "fake", KindTerminal)
		e.p.abort(s)
		synctest.Wait()
		require.Equal(t, ReleaseTimeout, waited)
		require.Equal(t, []string{"error"}, e.f.endsOf(s.ID))
		require.Contains(t, e.metrics(t), `werbot_gateway_credential_errors_total{feature="dynamic_db_users",op="release"} 1`)
		require.Contains(t, e.log.String(), "credential release failed")
	})
}

// TestReleaseBesideRecording: at a stop neither a release that hangs keeps the
// rest of the recording from the disk nor a disk that hangs the release; the
// end waits for both.
func TestReleaseBesideRecording(t *testing.T) {
	for name, tc := range map[string]struct{ release, disk time.Duration }{
		"release hangs": {release: time.Minute},
		"disk hangs":    {disk: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var released atomic.Bool
				is := dynIssuer("dynamic_db_users", "blocker")
				is.release = func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(tc.release):
						released.Store(true)
						return nil
					}
				}
				e := issuing(t, is)
				e.f.with(func(f *fakeControl) { f.upErr = errDown }) // the end stays in the spool
				recordTo(e.p, losingSpool{e.p.spool, func(int) error { time.Sleep(tc.disk); return nil }})
				s := e.open(t, "blocker", KindExec)
				go func() {
					_ = e.p.Run(t.Context(), s, funcConn{typ: "blocker", kinds: []Kind{KindExec}, serve: func(ctx context.Context, s *Session) error {
						<-ctx.Done()
						time.Sleep(time.Second) // so that the recorder's own timer comes after the drain
						s.Recording.Output([]byte("the last command"))
						return ctx.Err()
					}})
				}()
				synctest.Wait()

				e.p.drain(0)
				require.Equal(t, tc.disk == 0, e.p.spool.Pending(s.ID) > 0, "the recording is on the disk")
				require.Equal(t, tc.release == 0, released.Load(), "the credential is released")
				require.Empty(t, e.p.spool.PendingEnds(), "no end before both")
				time.Sleep(time.Minute)
				require.Equal(t, []uuid.UUID{s.ID}, e.p.spool.PendingEnds())
			})
		})
	}
}

// TestIssuerNotOnQueryPath: a session answering 100 queries gets one
// Issue and one release.
func TestIssuerNotOnQueryPath(t *testing.T) {
	a := dynIssuer("dynamic_db_users", "fake")
	e := issuing(t, a)
	s := e.open(t, "fake", KindExec)
	s.Exec = &Exec{Stdout: io.Discard, Stderr: io.Discard, SetExitStatus: func(int) {}}
	queries := 0
	require.NoError(t, e.p.Run(t.Context(), s, funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(_ context.Context, s *Session) error {
		for range 100 {
			if _, err := io.WriteString(s.Exec.Stdout, "row\n"); err != nil {
				return err
			}
			queries++
		}
		return nil
	}}))
	issues, releases := a.calls()
	require.Equal(t, 100, queries)
	require.Equal(t, 1, issues)
	require.Equal(t, 1, releases)
}
