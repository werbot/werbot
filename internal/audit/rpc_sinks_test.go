package audit_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/principal"
)

// sinkClient serves AuditSinkService (with the validate interceptor) as the
// principal named by X-User: admin and member of org a, admin of org b.
func sinkClient(t *testing.T, e sinkEnv) werbotv1connect.AuditSinkServiceClient {
	t.Helper()
	users := map[string]principal.Principal{"admin": e.admin(), "member": e.a.Principal(e.a.MemberID),
		"other": e.b.Principal(e.b.AdminID)}
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewAuditSinkServiceHandler(audit.NewSinkHandler(e.sinks), connect.WithInterceptors(validate.NewInterceptor())))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := users[r.Header.Get("X-User")]; ok {
			r = r.WithContext(principal.With(r.Context(), p))
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return werbotv1connect.NewAuditSinkServiceClient(srv.Client(), srv.URL)
}

func pbWebhook(name, url string) *werbotv1.AuditSink {
	return &werbotv1.AuditSink{Name: name, Kind: "webhook", Format: "native", Categories: []string{"audit"},
		Config: &werbotv1.AuditSinkConfig{Url: url}, Enabled: true}
}

// calls runs all seven methods as user on sink id and returns their codes.
func calls(t *testing.T, c werbotv1connect.AuditSinkServiceClient, user, id string) map[string]connect.Code {
	t.Helper()
	ctx := t.Context()
	sink := pbWebhook("x", "https://h.example.com")
	sink.Id = id
	from := timestamppb.New(time.Now())
	_, list := c.List(ctx, as(user, &werbotv1.AuditSinkServiceListRequest{}))
	_, create := c.Create(ctx, as(user, &werbotv1.AuditSinkServiceCreateRequest{Sink: sink}))
	_, update := c.Update(ctx, as(user, &werbotv1.AuditSinkServiceUpdateRequest{Sink: sink}))
	_, del := c.Delete(ctx, as(user, &werbotv1.AuditSinkServiceDeleteRequest{Id: id}))
	_, test := c.Test(ctx, as(user, &werbotv1.AuditSinkServiceTestRequest{Id: id}))
	_, reset := c.Reset(ctx, as(user, &werbotv1.AuditSinkServiceResetRequest{Id: id, From: from}))
	_, kinds := c.ListSinkKinds(ctx, as(user, &werbotv1.AuditSinkServiceListSinkKindsRequest{}))
	return map[string]connect.Code{"List": connect.CodeOf(list), "Create": connect.CodeOf(create), "Update": connect.CodeOf(update),
		"Delete": connect.CodeOf(del), "Test": connect.CodeOf(test), "Reset": connect.CodeOf(reset), "ListSinkKinds": connect.CodeOf(kinds)}
}

func TestAuditSinkRPC(t *testing.T) {
	e := newSinkEnv(t)
	c := sinkClient(t, e)
	ctx := t.Context()
	created, err := c.Create(ctx, as("admin", &werbotv1.AuditSinkServiceCreateRequest{Sink: pbWebhook("siem", "https://h.example.com")}))
	require.NoError(t, err)
	id := created.Msg.GetSink().GetId()
	assert.True(t, strings.HasPrefix(created.Msg.GetSecret(), "whsec_"))

	for user, want := range map[string]connect.Code{"member": connect.CodePermissionDenied, "": connect.CodeUnauthenticated} {
		for method, code := range calls(t, c, user, id) {
			assert.Equal(t, want, code, "%s as %q", method, user)
		}
	}
	codes := calls(t, c, "other", id)
	for _, method := range []string{"Update", "Delete", "Test", "Reset"} {
		assert.Equal(t, connect.CodeNotFound, codes[method], "%s of another organization's sink", method)
	}
	list, err := c.List(ctx, as("other", &werbotv1.AuditSinkServiceListRequest{}))
	require.NoError(t, err)
	assert.Len(t, list.Msg.GetSinks(), 1, "only the sink org b just created")
	kinds, err := c.ListSinkKinds(ctx, as("admin", &werbotv1.AuditSinkServiceListSinkKindsRequest{}))
	require.NoError(t, err)
	var names []string
	for _, k := range kinds.Msg.GetKinds() {
		names = append(names, k.GetKind())
	}
	assert.Equal(t, []string{"otlp", "syslog", "webhook"}, names)
	assert.True(t, proto.Equal(&werbotv1.AuditSinkKind{Kind: "syslog", Formats: []string{"ocsf", "native", "cef"}}, kinds.Msg.GetKinds()[1]))

	for name, mutate := range map[string]func(*werbotv1.AuditSink){
		"name Bad":       func(s *werbotv1.AuditSink) { s.Name = "Bad" },
		"kind":           func(s *werbotv1.AuditSink) { s.Kind = "kafka" },
		"kind pattern":   func(s *werbotv1.AuditSink) { s.Kind = "Kafka-1" },
		"config_json":    func(s *werbotv1.AuditSink) { s.ConfigJson = `{"a":"` + strings.Repeat("a", 16384) + `"}` },
		"format":         func(s *werbotv1.AuditSink) { s.Format = "json" },
		"no categories":  func(s *werbotv1.AuditSink) { s.Categories = nil },
		"dup categories": func(s *werbotv1.AuditSink) { s.Categories = []string{"audit", "audit"} },
		"category":       func(s *werbotv1.AuditSink) { s.Categories = []string{"all"} },
		"max_octets":     func(s *werbotv1.AuditSink) { s.Config.MaxOctets = 1000 },
		"long url":       func(s *werbotv1.AuditSink) { s.Config.Url = "https://h.example.com/" + strings.Repeat("a", 2048) },
	} {
		s := pbWebhook("ok", "https://h.example.com")
		mutate(s)
		_, err := c.Create(ctx, as("admin", &werbotv1.AuditSinkServiceCreateRequest{Sink: s}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
	}
	_, err = c.Reset(ctx, as("admin", &werbotv1.AuditSinkServiceResetRequest{Id: id}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "from is required")
	_, err = c.Update(ctx, as("admin", &werbotv1.AuditSinkServiceUpdateRequest{Sink: pbWebhook("siem", "https://h.example.com")}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "update needs the id")

	got, err := c.Test(ctx, as("admin", &werbotv1.AuditSinkServiceTestRequest{Id: id}))
	require.NoError(t, err, "a failed delivery is a result")
	assert.False(t, got.Msg.GetDelivered())
	assert.NotEmpty(t, got.Msg.GetError())
	_, err = c.Delete(ctx, as("admin", &werbotv1.AuditSinkServiceDeleteRequest{Id: id}))
	require.NoError(t, err)
}

// clientPEM is a self-signed certificate and its key in one PEM.
func clientPEM(t *testing.T) (all, key string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "werbot"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	require.NoError(t, err)
	kd, err := x509.MarshalECPrivateKey(k)
	require.NoError(t, err)
	key = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})) + key, key
}

// TestSinkSecretNeverReturned: answers carry has_secret only; the journal,
// the log and errors never hold a secret.
func TestSinkSecretNeverReturned(t *testing.T) {
	e := newSinkEnv(t)
	c := sinkClient(t, e)
	ctx := t.Context()
	r := newReceiver(t)
	pemAll, pemKey := clientPEM(t)
	hdrValue := "Bearer h-s3cret-value"

	hook, err := c.Create(ctx, as("admin", &werbotv1.AuditSinkServiceCreateRequest{Sink: pbWebhook("hook", r.srv.URL)}))
	require.NoError(t, err)
	whsec := hook.Msg.GetSecret()
	syslog, err := c.Create(ctx, as("admin", &werbotv1.AuditSinkServiceCreateRequest{Secret: pemAll, Sink: &werbotv1.AuditSink{
		Name: "sys", Kind: "syslog", Format: "cef", Categories: []string{"audit"},
		Config: &werbotv1.AuditSinkConfig{Address: "127.0.0.1:6514", Tls: true}, Enabled: true}}))
	require.NoError(t, err)
	otlp, err := c.Create(ctx, as("admin", &werbotv1.AuditSinkServiceCreateRequest{Secret: `{"authorization": "` + hdrValue + `"}`,
		Sink: &werbotv1.AuditSink{Name: "otel", Kind: "otlp", Format: "ocsf", Categories: []string{"audit"},
			Config: &werbotv1.AuditSinkConfig{Url: "http://127.0.0.1:4318"}, Enabled: true}}))
	require.NoError(t, err)
	assert.Empty(t, syslog.Msg.GetSecret())
	assert.Empty(t, otlp.Msg.GetSecret())

	var answers []proto.Message
	list, err := c.List(ctx, as("admin", &werbotv1.AuditSinkServiceListRequest{}))
	require.NoError(t, err)
	answers = append(answers, list.Msg)
	for _, s := range list.Msg.GetSinks() {
		assert.True(t, s.GetHasSecret(), s.GetName())
		upd, err := c.Update(ctx, as("admin", &werbotv1.AuditSinkServiceUpdateRequest{Sink: s}))
		require.NoError(t, err, s.GetName())
		reset, err := c.Reset(ctx, as("admin", &werbotv1.AuditSinkServiceResetRequest{Id: s.GetId(), From: timestamppb.Now()}))
		require.NoError(t, err, s.GetName())
		answers = append(answers, upd.Msg, reset.Msg)
	}
	e.runUntil(t, uuid.MustParse(hook.Msg.GetSink().GetId()), r, e.event(t, "member.invite"))
	_, err = c.Create(ctx, as("admin", &werbotv1.AuditSinkServiceCreateRequest{Secret: "whsec_" + hdrValue, Sink: pbWebhook("bad", r.srv.URL)}))
	require.Error(t, err)

	var texts []string
	for _, m := range answers {
		b, err := protojson.Marshal(m)
		require.NoError(t, err)
		texts = append(texts, "answer "+string(b))
	}
	// The sink API enqueues no job; export job args (ids only) are T8's.
	var data string
	require.NoError(t, e.pool.QueryRow(ctx, "SELECT coalesce(string_agg(data::text, ' '), '') FROM audit_event").Scan(&data))
	texts = append(texts, "audit "+data, "log "+e.logs.String(), "error "+err.Error())
	for _, text := range texts {
		for _, secret := range []string{whsec, whsec[6:], pemKey, "PRIVATE KEY", "h-s3cret"} {
			if strings.Contains(text, secret) {
				t.Fatal("a secret leaked into " + strings.Fields(text)[0])
			}
		}
	}
}

// TestModuleSinkSecretNeverReturned: a module sink's secret is never in an
// answer, the journal, the log, a job's args, last_error or an error.
func TestModuleSinkSecretNeverReturned(t *testing.T) {
	e := newKindEnv(t)
	c := sinkClient(t, e.sinkEnv)
	ctx := t.Context()
	const secret = "mod-s3cret-value"
	created, err := c.Create(ctx, as("admin", &werbotv1.AuditSinkServiceCreateRequest{Secret: secret, Sink: &werbotv1.AuditSink{
		Name: "siem", Kind: "fake_siem", Format: "ocsf", Categories: []string{"audit"}, Config: &werbotv1.AuditSinkConfig{},
		ConfigJson: `{"url": "https://siem.example.test"}`, Enabled: true}}))
	require.NoError(t, err)
	sink := created.Msg.GetSink()
	assert.True(t, sink.GetHasSecret())
	assert.JSONEq(t, `{"url": "https://siem.example.test"}`, sink.GetConfigJson())
	list, err := c.List(ctx, as("admin", &werbotv1.AuditSinkServiceListRequest{}))
	require.NoError(t, err)
	upd, err := c.Update(ctx, as("admin", &werbotv1.AuditSinkServiceUpdateRequest{Sink: sink}))
	require.NoError(t, err)
	rotated, err := c.Update(ctx, as("admin", &werbotv1.AuditSinkServiceUpdateRequest{Sink: sink, Secret: secret + "-2"}))
	require.NoError(t, err)
	reset, err := c.Reset(ctx, as("admin", &werbotv1.AuditSinkServiceResetRequest{Id: sink.GetId(), From: timestamppb.Now()}))
	require.NoError(t, err)
	e.fake.fail = errors.New("siem refused")
	e.event(t, "member.invite")
	lastError := func() (s string) {
		require.NoError(t, e.pool.QueryRow(ctx, "SELECT coalesce(last_error, '') FROM audit_sink WHERE id = $1", sink.GetId()).Scan(&s))
		return s
	}
	require.Eventually(t, func() bool {
		_ = export.Run(ctx, e.deps, e.a.OrgID, uuid.MustParse(sink.GetId())) // the failed delivery
		return lastError() != ""
	}, 20*time.Second, 20*time.Millisecond)
	assert.Equal(t, "siem refused", lastError(), "the export ran through the kind")
	bad := proto.CloneOf(sink)
	bad.ConfigJson = `{"dcr": "bad"}`
	_, err = c.Update(ctx, as("admin", &werbotv1.AuditSinkServiceUpdateRequest{Sink: bad, Secret: secret}))
	require.Error(t, err)

	texts := []string{"error " + err.Error(), "last_error " + lastError(), "log " + e.logs.String()}
	for _, m := range []proto.Message{created.Msg, list.Msg, upd.Msg, rotated.Msg, reset.Msg} {
		b, err := protojson.Marshal(m)
		require.NoError(t, err)
		texts = append(texts, "answer "+string(b))
	}
	for _, sql := range map[string]string{"audit": "SELECT coalesce(string_agg(data::text, ' '), '') FROM audit_event",
		"jobs": "SELECT coalesce(string_agg(args::text, ' '), '') FROM river_job"} {
		var s string
		require.NoError(t, e.pool.QueryRow(ctx, sql).Scan(&s))
		texts = append(texts, "table "+s)
	}
	for _, text := range texts {
		if strings.Contains(text, "s3cret") {
			t.Fatal("the module secret leaked into " + strings.Fields(text)[0])
		}
	}
}
