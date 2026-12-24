package supportaccess

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
)

const (
	// supportTestsPerHour is how many connection tests support may start in an
	// organization in an hour of the clock, all methods and people together. Those of
	// the customer do not count, and there is no limit on them.
	supportTestsPerHour = 10

	maxTestBody = 4 << 10
)

var (
	errTooManyTests = fmt.Errorf("too many connection tests: %w", apperr.ErrResourceExhausted)
	errTestFailed   = errors.New("connection test failed")

	// testObject is the id, the kind or the system that a test names: never an address.
	testObject = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// codec is how a unary request of Connect and its answer are written.
type codec struct {
	marshal   func(proto.Message) ([]byte, error)
	unmarshal func([]byte, proto.Message) error
}

var codecs = map[string]codec{
	"application/json":  {protojson.Marshal, protojson.Unmarshal},
	"application/proto": {proto.Marshal, proto.Unmarshal},
}

// connectionTest is a request to test one connection that the organization has stored.
type connectionTest struct {
	procedure protoreflect.MethodDescriptor
	object    string // what is tested
	body      []byte // the request, written anew: the handler reads what the event names
	mediaType string
	codec     codec
}

// testConnection admits a test: the limit, then the event support_access.test, which
// names the method and the object, and only then the call. Without the event there is
// no call. The person must have a role that may test, so that nothing else spends the limit.
func (g *gate) testConnection(r *http.Request, p principal.Principal) (http.Handler, error) {
	if !p.Manager() {
		return nil, errRefused
	}
	t, err := readTest(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	ok, err := rate.Allow(ctx, g.pool, "support_test:"+p.OrgID.String(), supportTestsPerHour, time.Hour)
	if err != nil {
		return nil, fmt.Errorf("supportaccess: limit of connection tests: %w", err)
	}
	if !ok {
		return nil, errTooManyTests
	}
	method := string(t.procedure.Parent().Name()) + "/" + string(t.procedure.Name())
	if err := g.record(ctx, p, auditlog.Event{Action: "support_access.test", TargetType: "connection", TargetID: t.object,
		Data: map[string]any{"method": method, "object": t.object}}); err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { g.serveTest(w, r, t) }), nil
}

// readTest reads a unary Connect request without compression whose only field names
// the object of the test. Everything else is refused, also a field that is new.
func readTest(r *http.Request) (connectionTest, error) {
	mediaType, raw, err := testBody(r)
	if err != nil {
		return connectionTest{}, err
	}
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(strings.ReplaceAll(strings.TrimPrefix(r.URL.Path, "/"), "/", ".")))
	if err != nil {
		return connectionTest{}, fmt.Errorf("supportaccess: method of a connection test: %w", err)
	}
	t := connectionTest{procedure: d.(protoreflect.MethodDescriptor), mediaType: mediaType, codec: codecs[mediaType]}
	req := dynamicpb.NewMessage(t.procedure.Input())
	if t.codec.unmarshal(raw, req) != nil || len(req.GetUnknown()) > 0 {
		return connectionTest{}, errRefused
	}
	if t.object, err = nameObject(req); err != nil {
		return connectionTest{}, err
	}
	t.body, err = t.codec.marshal(req)
	return t, err
}

// testBody reads the body, at most maxTestBody of it, and its type, a key of codecs.
func testBody(r *http.Request) (mediaType string, raw []byte, err error) {
	mediaType, _, _ = mime.ParseMediaType(r.Header.Get("Content-Type"))
	if _, ok := codecs[mediaType]; !ok || r.Method != http.MethodPost {
		return "", nil, errRefused
	}
	if encoding := r.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return "", nil, errRefused
	}
	raw, err = io.ReadAll(io.LimitReader(r.Body, maxTestBody+1))
	if err != nil || len(raw) > maxTestBody {
		return "", nil, errRefused
	}
	return mediaType, raw, nil
}

// nameObject returns what req names in its only field, an id as the object has it, so
// that the event is found by it.
func nameObject(req *dynamicpb.Message) (string, error) {
	fields := req.Descriptor().Fields()
	if fields.Len() != 1 || fields.Get(0).Kind() != protoreflect.StringKind || fields.Get(0).IsList() {
		return "", errRefused
	}
	field := fields.Get(0)
	object := req.Get(field).String()
	if !testObject.MatchString(object) {
		return "", errRefused
	}
	if field.Name() != "id" {
		return object, nil
	}
	id, err := uuid.Parse(object)
	if err != nil {
		return "", errRefused
	}
	return id.String(), nil
}

// serveTest runs t and answers its status alone: the texts of the other side, such
// as the reason of a failure, are for the customer.
func (g *gate) serveTest(w http.ResponseWriter, r *http.Request, t connectionTest) {
	r = r.Clone(r.Context())
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(t.body)), int64(len(t.body))
	r.Header.Del("Content-Length")
	r.Header.Del("Accept-Encoding") // the answer is read here
	got := &answer{header: http.Header{}, status: http.StatusOK}
	g.mux.ServeHTTP(got, r)

	res := dynamicpb.NewMessage(t.procedure.Output())
	if got.status != http.StatusOK || t.codec.unmarshal(got.body.Bytes(), res) != nil {
		_ = g.errw.Write(w, r, connect.NewError(connect.CodeFailedPrecondition, errTestFailed))
		return
	}
	status := dynamicpb.NewMessage(t.procedure.Output())
	res.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if f.Kind() == protoreflect.BoolKind && !f.IsList() {
			status.Set(f, v)
		}
		return true
	})
	body, err := t.codec.marshal(status)
	if err != nil {
		g.refuse(w, r, err)
		return
	}
	w.Header().Set("Content-Type", t.mediaType)
	_, _ = w.Write(body)
}

// answer keeps what a handler answers.
type answer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *answer) Header() http.Header         { return a.header }
func (a *answer) WriteHeader(status int)      { a.status = status }
func (a *answer) Write(b []byte) (int, error) { return a.body.Write(b) }
