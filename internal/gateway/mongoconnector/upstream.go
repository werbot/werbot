package mongoconnector

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"runtime"
	"slices"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// dialTimeout bounds a login to the database: the dial, TLS, hello, the
// one redirect to the primary and the authentication.
const dialTimeout = 10 * time.Second

// bufSize is the read and write buffer of each side of a session.
const bufSize = 64 << 10

var (
	errSetMismatch = errors.New("replica set name mismatch")
	errNoPrimary   = errors.New("no primary")
	errReply       = errors.New("unexpected reply")
)

// dialer is the session's guarded dialer (Session.Dial).
type dialer func(ctx context.Context, network, address string) (net.Conn, error)

// upstream is a connection to the database, logged in once dialUpstream
// returns it.
type upstream struct {
	conn  net.Conn
	r     *bufio.Reader
	hello bson.Raw // the database's hello reply
	reqID int32    // the last request id of the gateway's own commands
	wbuf  []byte
	stop  func() bool        // unregisters the login's cancel
	ra    *dbproxy.ReadAhead // of the session's replies; nil: none
}

// dialUpstream connects to the writable primary of cfg through dial over
// tcp, with TLS per tls_mode, and logs in as user with sec (SCRAM-SHA-256
// for a password, MONGODB-X509 for a client certificate, no login for an
// empty secret), all within dialTimeout. A secondary seed of replica_set
// is left once for the primary its hello names among its hosts (Ruling
// G13); without replica_set the seed must be a writable primary or mongos.
func dialUpstream(ctx context.Context, dial dialer, cfg *mongodbv1.Config, user string, sec gateway.Secret) (*upstream, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	var cert []byte
	if connector.CredentialKind(sec.Kind) == connector.CredentialClientCert {
		cert = sec.Value
	}
	up, err := connect(ctx, dial, cfg, cfg.GetHost(), strconv.Itoa(int(cfg.GetPort())), cert)
	if err != nil {
		return nil, err
	}
	primary, err := primaryOf(cfg, up.hello)
	if err == nil && primary != "" {
		up.close()
		up, err = redirect(ctx, dial, cfg, primary, cert)
	}
	if err == nil {
		err = up.login(cfg, user, sec)
	}
	if err == nil && !up.stop() {
		err = ctx.Err()
	}
	if err != nil {
		if up != nil {
			up.close()
		}
		return nil, err
	}
	_ = up.conn.SetDeadline(time.Time{})
	return up, nil
}

// redirect connects to the primary addr a secondary seed named; it must
// be the writable primary itself.
func redirect(ctx context.Context, dial dialer, cfg *mongodbv1.Config, addr string, cert []byte) (*upstream, error) {
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, errNoPrimary
	}
	up, err := connect(ctx, dial, cfg, host, p, cert)
	if err != nil {
		return nil, err
	}
	if again, err := primaryOf(cfg, up.hello); err != nil || again != "" {
		up.close()
		return nil, errNoPrimary
	}
	return up, nil
}

// connect dials host:port, verifies TLS against host and reads hello.
func connect(ctx context.Context, dial dialer, cfg *mongodbv1.Config, host, p string, cert []byte) (*upstream, error) {
	tlsCfg, err := sdkgw.ClientTLS(cfg.GetTlsMode(), cfg.GetCaPem(), host, cert)
	if err != nil {
		return nil, err
	}
	nc, err := dial(ctx, "tcp", net.JoinHostPort(host, p))
	if err != nil {
		return nil, err
	}
	dl, _ := ctx.Deadline()
	_ = nc.SetDeadline(dl)
	stop := context.AfterFunc(ctx, func() { _ = nc.SetDeadline(time.Unix(1, 0)) })
	if tlsCfg != nil {
		tc := tls.Client(nc, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			stop()
			_ = nc.Close()
			return nil, err
		}
		nc = tc
	}
	up := &upstream{conn: nc, r: bufio.NewReaderSize(nc, bufSize), stop: stop}
	if up.hello, err = up.command(helloCommand()); err != nil {
		up.close()
		return nil, err
	}
	return up, nil
}

// helloCommand is the gateway's hello to the database.
func helloCommand() bsoncore.Document {
	return bsoncore.NewDocumentBuilder().AppendInt32("hello", 1).AppendString("$db", "admin").
		AppendDocument("client", bsoncore.NewDocumentBuilder().
			AppendDocument("driver", bsoncore.NewDocumentBuilder().AppendString("name", "werbot").AppendString("version", "1").Build()).
			AppendDocument("os", bsoncore.NewDocumentBuilder().AppendString("type", runtime.GOOS).Build()).Build()).
		Build()
}

// primaryOf is "" when the node of hello h is the session's database, the
// address of its primary for one redirect, or why neither.
func primaryOf(cfg *mongodbv1.Config, h bson.Raw) (string, error) {
	writable := truthy(h, "isWritablePrimary") || truthy(h, "ismaster")
	rs := cfg.GetReplicaSet()
	switch {
	case rs == "" && (writable || stringOf(h, "msg") == "isdbgrid"):
		return "", nil
	case rs == "":
		return "", errNoPrimary
	case stringOf(h, "setName") != rs:
		return "", errSetMismatch
	case writable:
		return "", nil
	}
	primary := stringOf(h, "primary")
	if primary == "" || !slices.Contains(hosts(h), primary) {
		return "", errNoPrimary
	}
	return primary, nil
}

// hosts are the string values of the hosts array of h.
func hosts(h bson.Raw) []string {
	arr, ok := h.Lookup("hosts").ArrayOK()
	if !ok {
		return nil
	}
	values, _ := arr.Values()
	out := make([]string, 0, len(values))
	for _, v := range values {
		if s, ok := v.StringValueOK(); ok {
			out = append(out, s)
		}
	}
	return out
}

func stringOf(d bson.Raw, key string) string {
	s, _ := d.Lookup(key).StringValueOK()
	return s
}

func truthy(d bson.Raw, key string) bool {
	b, ok := d.Lookup(key).BooleanOK()
	return ok && b
}

// command sends the gateway's own command doc and returns the body of its
// reply; a reply with ok other than 1 is an error with its errmsg.
func (up *upstream) command(doc bsoncore.Document) (bson.Raw, error) {
	up.reqID++
	up.wbuf = mongodb.AppendMsg(up.wbuf[:0], up.reqID, 0, 0, bson.Raw(doc))
	if _, err := up.conn.Write(up.wbuf); err != nil {
		return nil, err
	}
	m, err := mongodb.ReadMessage(up.r)
	switch {
	case err != nil:
		return nil, err
	case m.OpCode != mongodb.OpMsg || m.Compressed || m.ResponseTo != up.reqID || m.Flags&mongodb.MoreToCome != 0:
		return nil, errReply
	}
	if ok, _ := m.Body.Lookup("ok").AsFloat64OK(); ok != 1 {
		code, _ := m.Body.Lookup("code").AsInt64OK()
		return nil, &commandError{code: code, msg: stringOf(m.Body, "errmsg")}
	}
	return m.Body, nil
}

// commandError is a reply to the gateway's own command with ok other
// than 1: its code and errmsg.
type commandError struct {
	code int64
	msg  string
}

func (e *commandError) Error() string { return e.msg }

// readAhead reads the session's replies through a goroutine that reads the
// connection ahead (dbproxy.ReadAhead); close ends it.
func (up *upstream) readAhead() {
	up.ra = dbproxy.NewReadAhead(up.r)
	up.r = bufio.NewReaderSize(up.ra, bufSize)
}

// close closes the connection; safe while another goroutine reads or writes it.
func (up *upstream) close() {
	up.stop()
	_ = up.conn.Close()
	if up.ra != nil {
		_ = up.ra.Close()
	}
}
