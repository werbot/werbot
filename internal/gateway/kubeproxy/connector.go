package kubeproxy

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpstream"
	"github.com/werbot/werbot/internal/platform/logging"
)

const (
	maxHeaderBytes    = 64 << 10
	readHeaderTimeout = 30 * time.Second
)

func init() { gateway.RegisterConnector(New()) }

// Connector serves the sessions of kubernetes resources: those of the https
// front (Handler) and the byte streams of werbot connect (Serve).
type Connector struct{}

// New is the kubernetes connector.
func New() *Connector { return &Connector{} }

// Type is the registry name of the type.
func (*Connector) Type() string { return kubernetes.TypeName }

// Kinds are the session kinds of a cluster.
func (*Connector) Kinds() []gateway.Kind { return []gateway.Kind{gateway.KindHTTP, gateway.KindStream} }

// DialsTarget marks the connector: the pipeline checks the address of the API
// server against the guard before the session starts. The connector reaches it
// only through Session.Dial.
func (*Connector) DialsTarget() {}

// NeedsPortToken marks the connector: a stream to a cluster comes from a local
// port that asks for a token (werbot connect), never from ssh -L.
func (*Connector) NeedsPortToken() {}

// AcceptsBearerAppToken is true: kubectl sends the app session token as
// Authorization: Bearer.
func (*Connector) AcceptsBearerAppToken() bool { return true }

// Handler serves the requests of the session; Run closes it when the session
// ends.
func (*Connector) Handler(ctx context.Context, s *gateway.Session) (http.Handler, error) {
	return handlerOf(ctx, s)
}

// Serve of an http session only waits for its end: requests reach Handler. Of a
// stream session it serves the requests that come on s.Stream.
func (*Connector) Serve(ctx context.Context, s *gateway.Session) error {
	if s.Kind == gateway.KindHTTP {
		<-ctx.Done()
		return nil
	}
	h, err := handlerOf(ctx, s)
	if err != nil {
		return err
	}
	if c, ok := h.(io.Closer); ok {
		defer c.Close() //nolint:errcheck // always nil
	}
	return httpstream.Serve(ctx, s.Stream, &http.Server{Handler: h, MaxHeaderBytes: maxHeaderBytes, ReadHeaderTimeout: readHeaderTimeout,
		ErrorLog: logging.HTTP(cmp.Or(s.Log, slog.Default()), s.Secret.Redact)})
}

// handlerOf is the handler of either kind of session. A session of an agent, and
// one that needs a pod identity this gateway has not, gets a handler that only
// says so: the client reads the reason, and nothing connects to the cluster. A
// setup the gateway cannot read is an error, which names no credential.
func handlerOf(ctx context.Context, s *gateway.Session) (http.Handler, error) {
	if err := refuseAgent(s); err != nil {
		return refusal(http.StatusForbidden, reasonForbidden, err), nil
	}
	// Not validated again: NewCluster and NewIdentity check what they use, and a
	// group that may not be sent is answered request by request.
	cfg, err := configOf(s.Resource)
	if err != nil {
		return nil, err
	}
	c, err := NewCluster(cfg, Access{Secret: s.Secret, Dial: s.Dial, PodIdentity: s.PodIdentity})
	switch {
	case errors.Is(err, errPodIdentity), errors.Is(err, ErrNotInCluster):
		return refusal(http.StatusServiceUnavailable, reasonUnavailable, err), nil
	case err != nil:
		return nil, err
	}
	h, err := NewHandler(ctx, s, c, cfg)
	if err != nil { // not h: a nil *Handler is no nil http.Handler
		return nil, err
	}
	return h, nil
}

// refusal answers every request of a session with the reason it is refused for.
func refusal(code int, reason string, err error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeStatus(w, code, reason, "werbot: "+err.Error())
	})
}

// modeOf is the mode of cfg; "" is in_cluster.
func modeOf(cfg *kubernetesv1.Config) string {
	return cmp.Or(cfg.GetMode(), kubernetes.ModeInCluster)
}

func configOf(r gateway.Resource) (*kubernetesv1.Config, error) {
	cfg := &kubernetesv1.Config{}
	if err := protojson.Unmarshal(r.Config, cfg); err != nil {
		return nil, errors.New("kubernetes: bad resource config")
	}
	return cfg, nil
}

// SameInputs reports whether a session of now would reach the same cluster in
// the same groups as one of was; both are fixed when a session starts.
func (*Connector) SameInputs(was, now gateway.AccessRequest) bool {
	if bytes.Equal(was.Resource.Config, now.Resource.Config) && slices.Equal(was.User.TeamIDs, now.User.TeamIDs) {
		return true
	}
	a, errA := inputsOf(was)
	b, errB := inputsOf(now)
	return errA == nil && errB == nil && slices.Equal(a, b)
}

// inputsOf are the mode, the server and the CA of the resource of r, then the
// groups of its user.
func inputsOf(r gateway.AccessRequest) ([]string, error) {
	cfg, err := configOf(r.Resource)
	if err != nil {
		return nil, err
	}
	groups, err := kubernetes.Groups(cfg, r.User.TeamIDs)
	return append([]string{modeOf(cfg), cfg.GetServer(), cfg.GetCaPem()}, groups...), err
}

// Probe asks the API server of r for its version, without a credential: an
// answer of any status means it is there, with a certificate the gateway trusts.
func (*Connector) Probe(ctx context.Context, r gateway.Resource, dial func(ctx context.Context, network, address string) (net.Conn, error)) error {
	cfg, err := configOf(r)
	if err != nil {
		return err
	}
	up, err := probeUpstream(cfg, gateway.PodIdentity(ctx))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, up.host.JoinPath("version").String(), nil)
	if err != nil {
		return err
	}
	tr := &http.Transport{DialContext: dial, TLSClientConfig: up.tls, DisableKeepAlives: true}
	res, err := tr.RoundTrip(req) // no client: a redirect is an answer
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// probeUpstream is where the cluster of cfg is; only its host and tls are used.
func probeUpstream(cfg *kubernetesv1.Config, podIdentity bool) (upstream, error) {
	if modeOf(cfg) == kubernetes.ModeKubeconfig { // upstreamOf would want the credential
		return serverUpstream(cfg)
	}
	return upstreamOf(cfg, Access{PodIdentity: podIdentity})
}
