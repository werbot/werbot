package gateway

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

var (
	goodCheck = ResourceCheck{OK: true, Warnings: []string{"w1", "w2"}, Version: "v1.2.3"}
	goodBeat  = reported{ok: true, warnings: []string{"w1", "w2"}, version: "v1.2.3"}
)

// A resource of a type with a ResourceChecker is checked in the next pass with
// its primary credential, then after ResourceCheckInterval, or at once on a new
// version of the resource or of the credential. Every heartbeat between repeats
// what the last check found.
func TestProberRunsResourceChecker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := useRC(t, always(goodCheck))
		e := newRCEnv(rcres(1, 77))
		require.Equal(t, goodBeat, e.beat(t))
		require.Equal(t, []credAsk{{uid(1), 77, "primary"}}, e.creds.asked(), "the snapshot's configuration version goes with the request")
		calls := f.calls()
		require.Len(t, calls, 1)
		require.Equal(t, uid(1), calls[0].id)
		require.NotNil(t, calls[0].in.Dial)
		require.True(t, calls[0].in.PodIdentity)
		require.True(t, bytes.Equal(calls[0].in.Primary.Value, []byte("primary-pw")), "the check gets the primary credential")

		for range 9 {
			time.Sleep(time.Minute)
			require.Equal(t, goodBeat, e.beat(t), "a heartbeat between two checks repeats the last one")
		}
		require.Len(t, f.calls(), 1, "nothing changed")
		time.Sleep(time.Minute)
		e.beat(t)
		require.Len(t, f.calls(), 2, "checked again after ResourceCheckInterval")

		e.creds.set(func(c *probeCreds) { c.version = 6 })
		e.beat(t)
		require.Len(t, f.calls(), 3, "a new version of the credential")
		e.setResources(rcres(1, 78))
		e.creds.set(func(c *probeCreds) { c.version = 78 })
		f.set(always(ResourceCheck{OK: true, Version: "v2"}))
		require.Equal(t, reported{ok: true, version: "v2"}, e.beat(t), "the new check replaces the warnings")
		require.Len(t, f.calls(), 4, "a new version of the resource")
	})
}

// A type without a ResourceChecker is not checked, and its result has neither
// warnings nor a version.
func TestResourceCheckOnlyOfCheckers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := useRC(t, always(goodCheck))
		e := newRCEnv(hres(1, "hprobe", "10.0.0.1"))
		require.Equal(t, reported{ok: true}, e.beat(t))
		require.Empty(t, f.calls())
		require.Empty(t, e.creds.asked())
	})
}

// A resource is ok when its probe and its last check are; the error is the
// first that failed. The end of one failure does not leave the other behind.
func TestResourceCheckFailureIsNotOK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := useRC(t, always(ResourceCheck{Error: "no rights", Version: "v1"}))
		e := newRCEnv(rcres(1, 1))
		require.Equal(t, reported{err: "no rights", version: "v1"}, e.beat(t))
		e.dials.setFail("10.0.2.1:6443", errors.New("connection refused"))
		require.Equal(t, reported{err: "connection refused", version: "v1"}, e.beat(t))
		e.dials.setFail("10.0.2.1:6443", nil)
		require.Equal(t, reported{err: "no rights", version: "v1"}, e.beat(t))
		f.set(always(goodCheck))
		time.Sleep(ResourceCheckInterval)
		require.Equal(t, goodBeat, e.beat(t))
	})
}

// A check that ends after the heartbeat took the probe result goes with the next
// heartbeat, not with the next pass. A readonly result that comes late carries
// the last check too.
func TestResourceCheckLateResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release, roRelease := make(chan struct{}), make(chan struct{})
		f := useRC(t, func(context.Context, Resource) ResourceCheck {
			<-release
			return ResourceCheck{Error: "no rights", Warnings: []string{"w1"}, Version: "v1"}
		})
		useRO(t, func(context.Context) (string, string) { <-roRelease; return ReadonlyOK, "" })
		r := rcres(1, 1)
		r.AgentReadonly = "pending"
		e := newRCEnv(r)
		require.Equal(t, reported{ok: true}, e.beat(t), "the probe does not wait for the check")
		require.Empty(t, e.h.take())
		close(release)
		want := reported{err: "no rights", warnings: []string{"w1"}, version: "v1"}
		require.Equal(t, want, e.taken(t))
		require.Empty(t, e.h.take(), "sent once until the next pass")

		close(roRelease)
		synctest.Wait()
		hs := e.h.take()
		require.Len(t, hs, 1)
		status, _, _ := readonlyOf(hs)
		require.Equal(t, ReadonlyOK, status)
		require.Equal(t, want, reported{hs[0].GetOk(), hs[0].GetError(), hs[0].GetWarnings(), hs[0].GetVersion()})

		release = make(chan struct{})
		f.set(func(context.Context, Resource) ResourceCheck { <-release; return goodCheck })
		time.Sleep(ResourceCheckInterval)
		require.Equal(t, want, e.beat(t), "the check still runs")
		close(release)
		require.Equal(t, goodBeat, e.taken(t), "the probe result is as it was before the failed check")
	})
}

// Checks that hang hold neither the pass nor, while one place is left, other
// resources; at most two run at a time and each ends after ResourceCheckTimeout.
func TestResourceCheckHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := func(ctx context.Context, r Resource) ResourceCheck {
			if r.ID != uid(1) {
				return goodCheck
			}
			<-ctx.Done()
			return ResourceCheck{Error: "no answer"}
		}
		f := useRC(t, hang)
		e := newRCEnv(rcres(1, 1), rcres(2, 1), rcres(3, 1), rcres(4, 1))
		start := time.Now()
		e.h.pass(t.Context(), uid(0), nil)
		require.Zero(t, time.Since(start), "the pass does not wait")
		synctest.Wait()
		require.Len(t, f.calls(), 4, "the other resources are checked meanwhile")
		for _, h := range e.h.take() {
			require.True(t, h.GetOk())
			require.Equal(t, h.GetResourceId() != uid(1).String(), h.GetVersion() == "v1.2.3")
		}
		e.pass(t.Context())
		require.Len(t, f.calls(), 4, "one check of a resource at a time")
		e.h.take()
		time.Sleep(ResourceCheckTimeout)
		require.Equal(t, reported{err: "no answer"}, e.taken(t))

		f = useRC(t, func(ctx context.Context, _ Resource) ResourceCheck { <-ctx.Done(); return ResourceCheck{} })
		e = newRCEnv(rcres(1, 1), rcres(2, 1), rcres(3, 1), rcres(4, 1))
		e.pass(t.Context())
		require.Equal(t, resourceCheckParallel, f.maxRunning())
		time.Sleep(2 * ResourceCheckTimeout)
		synctest.Wait()
		require.Len(t, f.calls(), 4)
		require.Equal(t, resourceCheckParallel, f.maxRunning())
	})
}

// A server that refuses the primary slot, as v1.2.0 does, or does not answer
// leaves the resource to its probe. The result of an earlier check stays.
func TestResourceCheckWithoutCredentialAnswer(t *testing.T) {
	for _, code := range []connect.Code{connect.CodeInvalidArgument, connect.CodeUnimplemented, connect.CodeUnavailable, connect.CodeFailedPrecondition} {
		synctest.Test(t, func(t *testing.T) {
			f := useRC(t, always(goodCheck))
			e := newRCEnv(rcres(1, 1))
			e.creds.set(func(c *probeCreds) { c.primaryErr = connect.NewError(code, errors.New("slot")) })
			require.Equal(t, reported{ok: true}, e.beat(t), code)
			require.Empty(t, f.calls())

			e.creds.set(func(c *probeCreds) { c.primaryErr = nil })
			require.Equal(t, goodBeat, e.beat(t), "asked again in the next pass")
			e.creds.set(func(c *probeCreds) { c.primaryErr = connect.NewError(code, errors.New("slot")) })
			require.Equal(t, goodBeat, e.beat(t), code)
		})
	}
}

// A resource without a credential is checked with none, for its mode may need
// none; a credential it gets is a new version.
func TestResourceCheckWithoutCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := useRC(t, always(goodCheck))
		e := newRCEnv(rcres(1, 4))
		e.creds.set(func(c *probeCreds) { c.primaryErr = connect.NewError(connect.CodeNotFound, errors.New("none")) })
		require.Equal(t, goodBeat, e.beat(t))
		require.Empty(t, f.calls()[0].in.Primary.Value)
		e.beat(t)
		require.Len(t, f.calls(), 1)
		e.creds.set(func(c *probeCreds) { c.primaryErr = nil })
		e.beat(t)
		require.Len(t, f.calls(), 2)
	})
}

// What a check says is bounded whatever the connector answers: valid UTF-8 of
// printable characters, 16 warnings and a version of 64 bytes cut between
// characters, together at most 600 bytes of the heartbeat.
func TestResourceCheckBounded(t *testing.T) {
	long := strings.Repeat("ж", 200)
	for name, c := range map[string]struct {
		in   ResourceCheck
		want reported
	}{
		"long":        {ResourceCheck{OK: true, Warnings: []string{"a" + long}, Version: "v" + long}, reported{true, "", []string{"a" + long[:62]}, "v" + long[:62]}},
		"not valid":   {ResourceCheck{Error: "a\xff\x00b\n" + long, Warnings: []string{"\x00", "w\xff\x00\u202e1", ""}, Version: "v\x001\xc3"}, reported{false, "ab" + long[:98], []string{"w1"}, "v1"}},
		"many":        {ResourceCheck{OK: true, Warnings: strings.Split(strings.Repeat("w ", 40), " ")}, reported{true, "", strings.Split(strings.Repeat("w ", 15)+"w", " "), ""}},
		"many, large": {ResourceCheck{OK: true, Warnings: []string{long, long, long, long, long, long, long, long, long, long}, Version: long}, reported{true, "", []string{long[:64], long[:64], long[:64], long[:64], long[:64], long[:64], long[:64], long[:64]}, long[:64]}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				useRC(t, always(c.in))
				got := newRCEnv(rcres(1, 1)).beat(t)
				require.Equal(t, c.want, got)
				require.True(t, utf8.ValidString(got.err+got.version+strings.Join(got.warnings, "")))
				require.LessOrEqual(t, proto.Size(&gatewayv1.ResourceHealth{Warnings: got.warnings, Version: got.version}), 600)
			})
		})
	}
}

// The credential is in no result, however the target hides it there, and in no
// log line.
func TestResourceCheckKeepsCredential(t *testing.T) {
	const pw = "primary-pw"
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	synctest.Test(t, func(t *testing.T) {
		filler := strings.Repeat("x", 60) // the cut falls into the credential
		useRC(t, always(ResourceCheck{Error: strings.Repeat("x", 95) + pw, Warnings: []string{pw, filler + pw, "primary\x00-pw"}, Version: filler + pw}))
		e := newRCEnv(rcres(1, 1))
		got := e.beat(t)
		require.Len(t, got.warnings, 3)
		text := got.err + got.version + strings.Join(got.warnings, "")
		require.False(t, strings.Contains(text, pw[:4]), "the credential is in the result")
		e.creds.set(func(c *probeCreds) { c.primaryErr = connect.NewError(connect.CodeUnavailable, errors.New("down")) })
		e.beat(t)
	})
	require.Contains(t, log.String(), "resource check skipped")
	require.False(t, strings.Contains(log.String(), pw), "the credential is in the log")
}

// A stopped gateway reports no check, and a resource this instance no longer
// probes leaves nothing behind.
func TestResourceCheckStoppedAndPruned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		useRC(t, func(ctx context.Context, _ Resource) ResourceCheck {
			<-ctx.Done()
			return ResourceCheck{Error: "stopped"}
		})
		e := newRCEnv(rcres(1, 1), rcres(2, 1), rcres(3, 1))
		ctx, cancel := context.WithCancel(t.Context())
		e.h.pass(ctx, uid(0), nil)
		cancel()
		synctest.Wait()
		require.Empty(t, e.h.checks.last)
		require.Empty(t, e.h.checks.running)

		useRC(t, always(goodCheck))
		e.pass(t.Context())
		require.Len(t, e.h.checks.last, 3)
		e.setResources(rcres(1, 1))
		e.pass(t.Context())
		require.Len(t, e.h.checks.last, 1)
		require.LessOrEqual(t, len(e.h.checks.waiting()), 1)
	})
}

// The checks of a pipeline use its control plane, its secret stores, its guarded
// dialer and its pod identity, which the embedded gateway has not.
func TestResourceCheckOfPipeline(t *testing.T) {
	for _, embedded := range []bool{true, false} {
		p := newPipeline(&fakeControl{connected: true}, Config{DenyLocalTargets: embedded}, slog.New(slog.DiscardHandler))
		t.Cleanup(p.stopNow)
		c := p.health.checks
		require.NotNil(t, c)
		require.Equal(t, !embedded, c.podIdentity)
		if embedded {
			_, err := c.dial(t.Context(), "tcp", "127.0.0.1:6443")
			require.ErrorIs(t, err, ErrTargetNotAllowed)
		}
		_, _, err := c.cred(t.Context(), uid(1), 1, "primary")
		require.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
		_, failed, err := c.resolve(t.Context(), []Secret{{Kind: "password", ref: "none://store/a"}})
		require.Error(t, err)
		require.Zero(t, failed)
	}
}
