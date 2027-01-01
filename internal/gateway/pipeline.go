package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/gateway/secrets"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// Errors of Pipeline.Open; the front turns them into user messages.
var (
	ErrNotReady        = errors.New("gateway is not ready")
	ErrBusy            = errors.New("gateway is busy")
	ErrTooManySessions = errors.New("you have too many open sessions on this gateway, close some and try again") // Config.MaxSessionsPerUser
	ErrDenied          = errors.New("access denied")
	ErrUnsupportedType = errors.New("resource type is not supported by this gateway")
	ErrUnsupportedKind = errors.New("session kind is not supported by the resource type")
	ErrSpoolMax        = errors.New("gateway: recording spool is full") // the user sees the ErrBusy text
	// ErrModuleUnavailable: a module the session requires runs on no
	// instance of the pool (the server's refusal) or not here.
	ErrModuleUnavailable = errors.New("required module not available in pool")
)

// Identity is how the front identified the user: "ssh-key" or "ssh-cert" and
// the SHA256 fingerprint of the key or certificate; Cert is the werbot
// identity of a certificate the front verified.
type Identity struct {
	Method, Value string
	Cert          *sshca.Identity
}

// control is the control plane of the pipeline; *tunnelClient implements it.
type control interface {
	AuthenticateUser(ctx context.Context, id Identity, ip netip.Addr) (User, error)
	CheckAppSession(ctx context.Context, tokenHash [32]byte, ip netip.Addr) (AppSession, error)
	StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes, paths []string, args startArgs) (started, error)
	RecordDenial(ctx context.Context, runID uuid.UUID, resource, command string, classes, reasons []string) (paused bool, err error)
	PinHostKey(ctx context.Context, sessionID, resourceID uuid.UUID, alg string, key []byte) error
	RequestApproval(ctx context.Context, r approvalRequest) (approvalTicket, error)
	GetWriteCredential(ctx context.Context, sessionID uuid.UUID, approvalID string, opSHA [32]byte) (Secret, error)
	GetProbeCredential(ctx context.Context, resourceID uuid.UUID, configVersion int64, slot string) (Secret, int64, error)
	ReportMCPTools(ctx context.Context, sessionID, resourceID uuid.UUID, tools []MCPTool) ([]MCPToolPin, error)
	RefreshCredential(ctx context.Context, sessionID uuid.UUID) (Secret, error)
	secrets.Control // login material of the secret stores
	SignTargetCert(ctx context.Context, sessionID uuid.UUID, login string, publicKey []byte) ([]byte, error)
	GetApproval(ctx context.Context, id string) (status string, err error)
	SubscribeApproval(id string) (decided <-chan struct{}, unsubscribe func())
	Policy() *Policy
	PolicyChanged() <-chan struct{} // receives after a new Policy is stored
	Connected() bool
	DisconnectedSince() time.Time // zero while Connected; else when the tunnel was lost
	Held() bool                   // the tunnel is lost because the server is held
}

// endCause cancels a session context; its text is the end reason.
type endCause string

func (c endCause) Error() string { return string(c) }

const (
	causeShutdown endCause = "gateway_shutdown"
	causeInternal endCause = "internal_error"
)

// errServed cancels a session context once Serve returned: a later cancel
// (revoke, idle) no longer changes the end reason.
var errServed = errors.New("session served")

// Pipeline opens sessions against the control plane and runs them on connectors.
type Pipeline struct {
	ctl    control
	cfg    Config
	active *activeSessions
	spool  *recorder.Spool // session ends and recordings on their way to the server; set by serve
	log    *slog.Logger

	busy, notReady, spoolFull, panics *metrics.Counter
	meters                            meters
	tooMany                           *metrics.Counter
	denials                           *denials
	queryDenials                      queryDenials  // agent operation denials on their way to RecordDenial
	beats                             atomic.Uint64 // heartbeats built
	guard                             localGuard
	health                            *prober
	resolver                          *secrets.Resolver // credential references of the snapshot's secret stores
	dial                              func(ctx context.Context, network, address string) (net.Conn, error)
	now                               func() time.Time
	dropped                           *metrics.Counter // live view events observers lost: they fell behind

	stop    context.Context // canceled at the end of drain: the front closes its connections
	stopNow context.CancelFunc

	flushTimeout time.Duration // of a stop: without progress, for the delivery of the ends, for clients; all together twice that
}

// newPipeline builds a pipeline; nil cfg.Recording is NopRecording, nil cfg.Metrics a
// private registry, zero cfg.SpoolMax DefaultSpoolMax. The caller sets p.spool.
func newPipeline(ctl control, cfg Config, logger *slog.Logger) *Pipeline {
	if cfg.Recording == nil {
		cfg.Recording = NopRecording
	}
	if cfg.Metrics == nil {
		cfg.Metrics = metrics.NewRegistry()
	}
	if cfg.SpoolMax == 0 {
		cfg.SpoolMax = DefaultSpoolMax
	}
	reg := cfg.Metrics
	const rejectedHelp = "Sessions refused before start, by reason."
	stop, stopNow := context.WithCancel(context.Background())
	p := &Pipeline{
		ctl: ctl, cfg: cfg, log: logger, stop: stop, stopNow: stopNow,
		active:       newActiveSessions(reg.Gauge("werbot_gateway_sessions_active", "Sessions holding a MaxSessions slot."), logger),
		busy:         reg.Counter("werbot_gateway_sessions_rejected_total", rejectedHelp, "reason", "busy"),
		tooMany:      reg.Counter("werbot_gateway_sessions_rejected_total", rejectedHelp, "reason", "user_limit"),
		notReady:     reg.Counter("werbot_gateway_sessions_rejected_total", rejectedHelp, "reason", "not_ready"),
		spoolFull:    reg.Counter("werbot_gateway_sessions_rejected_total", rejectedHelp, "reason", "spool_full"),
		panics:       panicCounter(reg),
		meters:       newMeters(reg),
		denials:      newDenials(reg),
		guard:        localGuard{deny: cfg.DenyLocalTargets, hosts: cfg.DenyHosts},
		flushTimeout: 10 * time.Second,
		now:          time.Now,
		dropped:      reg.Counter("werbot_gateway_observer_drops_total", "Live view events an observer lost: it fell behind."),
	}
	p.dial = p.guard.dialer()
	p.resolver = secrets.New(ctl, p.dial, !cfg.DenyLocalTargets, reg, cfg.Licenses.Grant, logger) // embedded: no pod token (hostAuth)
	p.health = newProber(ctl.Policy, tcpProbe(p.dial), reg)
	p.health.probeDial, p.health.stores = p.dial, p.resolver
	p.health.podIdentity = cfg.podIdentity()
	p.health.guard, p.health.log = p.guard, logger
	p.health.readonly = newReadonlyChecks(p.probeCredential, p.resolveAll, p.dial, reg)
	p.health.checks = newResourceChecks(p.probeCredential, p.resolveAll, p.dial, cfg.podIdentity())
	p.health.checks.panics = p.panics
	return p
}

// open fills s and returns the request it decided, also with an error, for the denial. After
// an approval wait that is the recheck's: the session runs on its user and resource.
func (p *Pipeline) open(ctx context.Context, r OpenRequest, s *Session) (AccessRequest, error) {
	count := func(u User) error {
		if s.holder != uuid.Nil {
			return nil
		}
		if err := p.active.takeFor(u, p.cfg.MaxSessionsPerUser); err != nil {
			return err
		}
		s.holder = u.ID // whatever ends the open from here on gives the slot back
		return nil
	}
	if h := r.Handshake; h != nil { // before the server is asked again who it is
		if err := count(h.User); err != nil {
			return AccessRequest{User: h.User}, err
		}
	}
	pol, req, host, err := p.decide(ctx, r, count)
	if err == nil {
		err = webTicketMatches(req.User, r, req.Resource)
	}
	if err != nil {
		return req, err
	}
	typ, _ := connector.Lookup(req.Resource.Type)
	if err := p.sftpCheck(pol, r, typ); err != nil {
		return req, err
	}
	recorded, format := r.recording(typ)
	if err := p.servable(ctx, r, req.Resource, host, recorded); err != nil {
		return req, err
	}
	if err := p.shellBeforeCommand(pol, req, r, typ); err != nil {
		return req, err
	}
	if pol, req, err = p.authorizeCommand(ctx, pol, withExecAction(req, r, typ), commandInput{Text: r.Command, Cwd: "~", Shown: r.approval()}, r.Notice); err != nil {
		return req, err
	}
	if err := p.cfg.Runtime.awaitCallbacks(ctx); err != nil { // pol is final: the modules must know its snapshot
		return req, err
	}
	var gates []Gate
	var filter *Filter
	parts := p.cfg.Runtime.partsSum() // before the filters are asked: a newer one closes an agent's warm session (closeOnNewParts)
	if req, gates, filter, err = p.authorizeSession(ctx, pol, req, r, typ); err != nil {
		return req, err
	}
	u, res := req.User, req.Resource
	args, stream, err := p.preSession(ctx, r, res, startOf(u, r))
	if err != nil {
		return req, err
	}
	st, err := p.start(ctx, r, req, args)
	if err != nil {
		return req, err
	}
	id, secret := st.ID, st.Secret
	s.ID, s.Recording = id, NopRecording(id, 0, 0, "") // for Open, when a panic passes from here on
	rec := p.recording(id, r, recorded, format)
	t := &tracked{req: req, kind: r.Kind, host: host, version: pol.Version(), parts: parts, started: time.Now(), accessEnds: st.AccessEnds, rec: rec}
	t.idle, t.max = limits(res, r.Kind, p.cfg)
	p.track(id, t) // reported in heartbeats from now on, so the server keeps the session
	*s = Session{
		ID: id, Kind: r.Kind, Front: r.Front, User: u, Resource: res, Secret: secret, ClientIP: r.ClientIP, Target: r.Target, Stream: stream,
		PreSession: args.preState, Command: r.Command, Classes: req.Classes, Paths: req.Paths, Console: req.Console,
		SignCert: p.signCert(id), CheckHostCert: p.checkHostCert, admin: st.Admin,
		PinKey:       func(alg string, key []byte) error { return p.pinKey(id, res, alg, key) },
		Dial:         p.dial,
		Recording:    rec,
		Metrics:      p.cfg.Metrics,
		Log:          p.log,
		gates:        gates,
		filter:       filter,
		Restrictions: filter.restrictions(),
		holder:       s.holder,
	}
	s.CheckCommand = p.commandChecker(req, r, s)
	return req, nil
}

// Run serves s on c until it ends, then spools the session end with its counters,
// closes the recording and frees the slot. A connector panic ends only this
// session. A terminal ended by the sweeper is told why, once the session has ended: a
// client that does not read holds only the text.
func (p *Pipeline) Run(ctx context.Context, s *Session, c Connector) error {
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var term io.Writer // for the close text: the output of the session itself ends with sctx
	if s.Terminal != nil {
		term = s.Terminal.ReadWriter
	}
	meter{sctx, p.active.bind(sctx, s.ID, s.tellHeld(sctx, cancel)), p.meters}.wrap(s)
	s.Dial = dialWithin(sctx, s.Dial)
	c = p.withHTTP(sctx, s, c)
	p.bindFilter(s, cancel)
	s.trackOutcome()
	endChildren := p.withChildren(sctx, s)
	panicked, err := p.serve(sctx, s, c, cancel)
	s.HTTP.markReady() // a session that never reached Serve (handler panic, gate refusal)
	cancel(errServed)
	endChildren()
	reason := s.ended(sctx, err)
	if panicked { // also after a client cancel or drain
		reason = string(causeInternal)
	}
	if reason == "error" && err != nil && s.gate.closeText(reason) == "" { // a lost web stream is "error" without a connector error; a failed gate logs itself
		p.log.Warn("session: connector failed", "session_id", s.ID, "type", c.Type(), "error", s.redact(err.Error()))
	}
	if reason == string(causeOverflow) {
		p.log.Warn("session: ended, its unread input was over the memory limit of the gateway", "session_id", s.ID)
	}
	dropInput(ctx)
	p.finish(ctx, s, reason)
	if text := cmp.Or(s.gate.closeText(reason), closedText(sctx, reason)); text != "" && term != nil {
		say(term, text) // after Serve: never concurrent with the connector's writes
	}
	return err
}

// errConnectorPanic is the Run error of a session whose connector panicked.
var errConnectorPanic = errors.New("connector panicked")

func (p *Pipeline) serve(ctx context.Context, s *Session, c Connector, cancel context.CancelCauseFunc) (panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			cancel(causeInternal)
			p.panics.Inc()
			p.log.Error("session: connector panic", "session_id", s.ID, "type", c.Type(),
				"panic", s.redact(fmt.Sprint(r)), "stack", s.redact(string(debug.Stack())))
			panicked, err = true, fmt.Errorf("%w: %s", errConnectorPanic, c.Type())
		}
	}()
	if !p.startGated(ctx, s, c, cancel) {
		return false, nil
	}
	defer filterOutput(ctx, s)()        // after the mask: closes the filter streams after its flush
	defer maskExec(s, p.ctl.Policy())() // flushes right after Serve, before Run returns
	ctx = WithHooks(ctx, p.hooks(s))
	if s.Console {
		return false, c.(ConsoleServer).ServeConsole(ctx, s) // Open checked it: never a raw shell
	}
	return false, c.Serve(ctx, s)
}

// abort ends a session that Open returned but no connector ran.
func (p *Pipeline) abort(s *Session) { p.finish(context.Background(), s, "error") }

// finish releases the issued credentials and writes the rest of the recording, spools EndSession and closes the
// recording (contract §3.3). The first two run side by side, so that neither a database that does not answer holds back
// the recording nor a slow disk the release; the end waits for both. A gateway that dies before the end is spooled
// leaves the session without one, so an end always means that the recording was written; one that lost a part ends with
// recording_unavailable. end.json comes before the recording is closed, so FinishRecording never overtakes the end, and
// the id stays in the heartbeat (active or a pending end) throughout. Then it frees the slot. Only the first call does it.
func (p *Pipeline) finish(ctx context.Context, s *Session, reason string) {
	if s.finished.Swap(true) {
		return
	}
	defer func() {
		p.active.done(s.ID)
		p.active.release(s.holder)
	}()
	s.gate.stop()
	var released sync.WaitGroup
	released.Go(func() { p.release(ctx, s) }) // it recovers a panic of a module
	var final *gatewayv1.SessionCounters
	if c := p.active.countersOf(s.ID); c != nil {
		final = countersProto(s.ID, c.load())
	}
	err := s.Recording.Flush()
	released.Wait() // before the end: a module drops what it issued first
	if err != nil && reason != recorder.EndReasonRecordingUnavailable {
		p.log.Error("session: the recording is not whole", "session_id", s.ID, "reason", reason, "error", err)
		reason = recorder.EndReasonRecordingUnavailable
	}
	if err := p.spool.End(s.ID, reason, final, withFetches(s.result(), s)); err != nil {
		p.log.Error("session: end not spooled; the server closes it as lost", "session_id", s.ID, "reason", reason, "error", err)
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.Recording.Close(cctx); err != nil {
		p.log.Warn("session: recording close failed", "session_id", s.ID, "error", err)
	}
}

// endReason is the cause the session context was canceled with; a normal end or
// a client cancel is "closed", a connector error "error". errServed is no cause.
func endReason(ctx context.Context, err error) string {
	cause := context.Cause(ctx)
	var c endCause
	if errors.As(cause, &c) {
		return string(c)
	}
	if err == nil || (ctx.Err() != nil && !errors.Is(cause, errServed)) {
		return "closed"
	}
	return "error"
}
