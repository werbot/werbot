package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/gateway/secrets"
	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

// newRefEnv is a pipe env whose control plane hands out testRef, resolved
// against a store "main" returning valueMarker; it logs at debug level and
// spools into dir.
func newRefEnv(t *testing.T) (e *pipeEnv, store *storeFake, dir string) {
	t.Helper()
	e = newPipeEnv(t, 10)
	e.p.log = slog.New(slog.NewTextHandler(e.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	dir = t.TempDir()
	sp, err := recorder.OpenSpool(dir, e.f, recorder.SpoolOptions{RetryMin: 10 * time.Millisecond, RetryMax: 50 * time.Millisecond}, e.p.log)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sp.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	e.p.spool = sp
	return e, useRef(t, e.p, e.f, testRef, valueMarker), dir
}

// onlyEnd waits for the one EndSession of the test and returns its session and reason.
func (e *pipeEnv) onlyEnd(t *testing.T) endCall {
	t.Helper()
	var ends []endCall
	require.Eventually(t, func() bool {
		e.f.with(func(f *fakeControl) { ends = append([]endCall(nil), f.ends...) })
		return len(ends) == 1
	}, 5*time.Second, 5*time.Millisecond)
	return ends[0]
}

func TestOpenResolvesCredentialRef(t *testing.T) {
	e, store, _ := newRefEnv(t)
	s := e.open(t, "fake", KindExec)
	if s.Secret.Kind != "password" || !bytes.Equal(s.Secret.Value, []byte(valueMarker)) {
		t.Fatal("the session does not carry the resolved credential")
	}
	fetches, _ := store.counts()
	require.Equal(t, 1, fetches, "one fetch per session")
	require.Equal(t, sdksecrets.Ref{Store: "main", Mount: "secret", Path: "app", Key: "password"}, store.refs[0])
	e.p.abort(s)
}

// A session whose credential has no reference resolves nothing and reports no fetch.
func TestOpenWithoutRefFetchesNothing(t *testing.T) {
	e := newPipeEnv(t, 10)
	store := withStore(t, e.p, valueMarker)
	s := e.open(t, "fake", KindExec)
	require.Equal(t, Secret{Kind: "password", Value: []byte("s3cret-value")}, s.Secret)
	require.Nil(t, withFetches(nil, s))
	e.p.abort(s)
	require.Equal(t, s.ID, e.onlyEnd(t).id)
	fetches, _ := store.counts()
	require.Zero(t, fetches)
	require.Nil(t, endResult(s.ID), "no result for a session without a reference")
}

// A store that is down refuses the new session after StartSession: the
// session ends "error" with the failed fetch, its slot is freed once, no
// denial is recorded and the failure is logged once without detail.
func TestOpenRefUnavailableAbortsSession(t *testing.T) {
	e, store, _ := newRefEnv(t)
	store.set(func(f *storeFake) { f.err = fmt.Errorf("%w: vault read status 503", sdksecrets.ErrUnavailable) })
	_, err := e.p.Open(t.Context(), e.req("fake", KindExec))
	require.ErrorIs(t, err, sdksecrets.ErrUnavailable)
	end := e.onlyEnd(t)
	require.Equal(t, "error", end.reason)
	require.Equal(t, []secrets.Fetch{{Store: "main", Mount: "secret", Path: "app", Error: "credential store unavailable"}}, endResult(end.id).SecretFetches)
	require.Zero(t, e.p.active.used(), "slot freed")
	require.NotContains(t, e.log.String(), "slot released twice")
	require.Empty(t, e.p.denials.take(), "a store failure is no denial")
	require.Equal(t, 1, strings.Count(e.log.String(), "session: credential reference failed"))
	require.Contains(t, e.log.String(), "store=main mount=secret path=app result=unavailable")
	e.f.with(func(f *fakeControl) { require.Contains(t, f.events, "close", "the recording is closed") })
}

// A store missing from the snapshot is a missing reference; nothing is fetched.
func TestOpenRefNotFound(t *testing.T) {
	e, store, _ := newRefEnv(t)
	e.p.ctl.(*refControl).ref = "vault://other/secret/app#password"
	_, err := e.p.Open(t.Context(), e.req("fake", KindExec))
	require.ErrorIs(t, err, sdksecrets.ErrNotFound)
	end := e.onlyEnd(t)
	require.Equal(t, []secrets.Fetch{{Store: "other", Mount: "secret", Path: "app", Error: "credential reference not found"}}, endResult(end.id).SecretFetches)
	fetches, _ := store.counts()
	require.Zero(t, fetches)
	require.Contains(t, e.log.String(), "result=not_found")
}

// A reference that does not parse refuses the session and is left out of
// the fetches: it has no store the audit could name (Ruling T7-b).
func TestOpenRefUnparsable(t *testing.T) {
	e, _, _ := newRefEnv(t)
	e.p.ctl.(*refControl).ref = "vault://Main"
	_, err := e.p.Open(t.Context(), e.req("fake", KindExec))
	require.ErrorIs(t, err, sdksecrets.ErrNotFound)
	end := e.onlyEnd(t)
	require.Equal(t, "error", end.reason)
	require.Nil(t, endResult(end.id), "no fetch to report")
}

// A resolved value the connectors of its kind cannot parse refuses the
// session as a missing reference (Ruling T7-a); the error never carries it.
func TestOpenRefUnusableValue(t *testing.T) {
	for _, kind := range []string{"private_key", "client_cert", "headers"} {
		t.Run(kind, func(t *testing.T) {
			e, _, _ := newRefEnv(t)
			e.p.ctl.(*refControl).kind = kind
			_, err := e.p.Open(t.Context(), e.req("fake", KindExec))
			require.ErrorIs(t, err, sdksecrets.ErrNotFound)
			if strings.Contains(err.Error(), valueMarker) {
				t.Fatal("the error carries the value")
			}
			end := e.onlyEnd(t)
			require.Equal(t, "credential reference not found", endResult(end.id).SecretFetches[0].Error)
			m := e.metrics(t)
			require.Contains(t, m, `werbot_gateway_secret_fetches_total{result="not_found"} 1`)
			require.Contains(t, m, `werbot_gateway_secret_fetches_total{result="ok"} 0`)
		})
	}
	t.Run("headers ok", func(t *testing.T) {
		e, store, _ := newRefEnv(t)
		e.p.ctl.(*refControl).kind = "headers"
		store.set(func(f *storeFake) { f.value = []byte(`{"X-Api-Key":"` + valueMarker + `"}`) })
		s := e.open(t, "fake", KindExec)
		e.p.abort(s)
	})
}

// A store going down refuses new sessions; an active one keeps running.
func TestPipelineStoreDownDeniesNewKeepsActive(t *testing.T) {
	e, store, _ := newRefEnv(t)
	a := e.open(t, "fake", KindExec)
	proceed, reply := make(chan struct{}), make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- e.p.Run(t.Context(), a, funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(context.Context, *Session) error {
			<-proceed
			reply <- "still-alive"
			return nil
		}})
	}()
	store.set(func(f *storeFake) { f.err = sdksecrets.ErrUnavailable })
	_, err := e.p.Open(t.Context(), e.req("fake", KindExec))
	require.ErrorIs(t, err, sdksecrets.ErrUnavailable)
	require.True(t, e.inHeartbeat(a.ID))
	close(proceed)
	require.Equal(t, "still-alive", <-reply)
	require.NoError(t, <-done)
	require.Eventually(t, func() bool { return len(e.f.endsOf(a.ID)) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, []string{"closed"}, e.f.endsOf(a.ID))
}

// end.json carries where the session's references point, never the value,
// and the end delivers them.
func TestEndSessionCarriesSecretFetches(t *testing.T) {
	e, _, dir := newRefEnv(t)
	e.f.with(func(f *fakeControl) { f.upErr = errDown })
	s := e.open(t, "fake", KindExec)
	require.NoError(t, e.p.Run(t.Context(), s, funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(context.Context, *Session) error { return nil }}))
	b, err := os.ReadFile(filepath.Join(dir, s.ID.String(), "end.json")) //nolint:gosec // a file of the test's spool
	require.NoError(t, err)
	require.Contains(t, string(b), `"secret_fetches":[{"store":"main","mount":"secret","path":"app"}]`)
	if bytes.Contains(b, []byte(valueMarker)) || bytes.Contains(b, []byte(jwtMarker)) {
		t.Fatal("end.json holds secret material")
	}
	e.f.with(func(f *fakeControl) { f.upErr = nil })
	require.Equal(t, s.ID, e.onlyEnd(t).id)
	require.Equal(t, []secrets.Fetch{{Store: "main", Mount: "secret", Path: "app"}}, endResult(s.ID).SecretFetches)
}

// The approved write credential of a session with a reference is fetched
// again and joins the session's fetches.
func TestWriteCredentialRefResolved(t *testing.T) {
	e, store, _ := newRefEnv(t)
	s := e.open(t, "fake", KindExec)
	e.p.ctl.(*refControl).ref = "vault://main/secret/app-write#password?version=4"
	sec, err := e.p.hooks(s).WriteCredential(t.Context(), uuid.NewString(), sha256.Sum256([]byte("delete from t")))
	require.NoError(t, err)
	if !bytes.Equal(sec.Value, []byte(valueMarker)) {
		t.Fatal("the write credential is not the resolved value")
	}
	fetches, _ := store.counts()
	require.Equal(t, 2, fetches)
	e.p.abort(s)
	require.Equal(t, []secrets.Fetch{{Store: "main", Mount: "secret", Path: "app"}, {Store: "main", Mount: "secret", Path: "app-write", Version: 4}},
		endResult(e.onlyEnd(t).id).SecretFetches)
}

// The read-only check resolves a reference through the same resolver; a
// failure is a check error, never an empty credential, and is not audited.
func TestProbeCredentialRefResolved(t *testing.T) {
	e, store, _ := newRefEnv(t)
	sec, version, err := e.p.health.readonly.cred(t.Context(), uuid.New(), 3, slotAgentReadonly)
	require.NoError(t, err)
	require.EqualValues(t, 7, version)
	secs, failed, err := e.p.health.readonly.resolve(t.Context(), []Secret{sec})
	require.NoError(t, err)
	require.Equal(t, -1, failed)
	if !bytes.Equal(secs[0].Value, []byte(valueMarker)) {
		t.Fatal("the probe credential is not the resolved value")
	}
	store.set(func(f *storeFake) { f.err = sdksecrets.ErrUnavailable })
	secs, failed, err = e.p.health.readonly.resolve(t.Context(), []Secret{sec})
	require.ErrorIs(t, err, sdksecrets.ErrUnavailable)
	require.Zero(t, failed)
	require.Empty(t, secs)
	require.NotContains(t, e.log.String(), "session: credential reference failed", "a check has no session")
}

// A session reports at most maxFetches distinct fetches; a repeat is merged
// and a fetch without a store is left out.
func TestSessionFetchesBounded(t *testing.T) {
	s := &Session{}
	for i := range maxFetches + 6 {
		s.fetches.add(fetchOf("main", fmt.Sprintf("p%d", i), 0, ""))
		s.fetches.add(fetchOf("main", fmt.Sprintf("p%d", i), 0, ""))
	}
	s.fetches.add(fetchOf("", "", 0, "credential reference not found"))
	r := withFetches(&recorder.SessionResult{Command: "ls"}, s)
	require.Equal(t, "ls", r.Command)
	require.Len(t, r.SecretFetches, maxFetches)
	require.Equal(t, "p0", r.SecretFetches[0].Path)
	require.Equal(t, fmt.Sprintf("p%d", maxFetches-1), r.SecretFetches[maxFetches-1].Path)
}

// The embedded gateway refuses a loopback store address when local targets
// are denied: the provider dials through the pipeline's guarded dialer.
func TestVaultDialGuarded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	for _, deny := range []bool{true, false} {
		p := newPipeline(&fakeControl{connected: true}, Config{DenyLocalTargets: deny}, slog.New(slog.DiscardHandler))
		t.Cleanup(p.stopNow)
		st, f := testStore(t, valueMarker)
		st.Address = "https://" + ln.Addr().String()
		f.set(func(f *storeFake) { f.dial = true })
		p.resolver.Update([]*gatewayv1.SecretStore{st})
		_, err := p.resolve(t.Context(), nil, Secret{Kind: "password", ref: testRef})
		if deny {
			require.ErrorIs(t, err, sdksecrets.ErrUnavailable, "loopback refused")
		} else {
			require.NoError(t, err, "the same address is dialled when local targets are allowed")
		}
	}
}

// The embedded gateway (local targets denied) refuses the kubernetes method
// without reading the pod's token; a standalone gateway, or the embedded one
// with the loopback opt-in, reads it.
func TestVaultPodTokenGuarded(t *testing.T) {
	for _, deny := range []bool{true, false} {
		p := newPipeline(&fakeControl{connected: true}, Config{DenyLocalTargets: deny}, slog.New(slog.DiscardHandler))
		t.Cleanup(p.stopNow)
		st, _ := testStore(t, valueMarker)
		st.AuthMethod = "kubernetes"
		p.resolver.Update([]*gatewayv1.SecretStore{st})
		_, err := p.resolve(t.Context(), nil, Secret{Kind: "password", ref: testRef})
		refused := err != nil && strings.Contains(err.Error(), "local targets denied")
		require.Equal(t, deny, refused, "deny %v", deny)
	}
}
