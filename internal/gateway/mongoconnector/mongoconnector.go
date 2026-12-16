// Package mongoconnector serves "mongodb" sessions: the gateway logs in to
// the database (SCRAM-SHA-256 or X.509), answers the client's hello as a
// standalone server, checks every command and copies the replies frame by
// frame.
package mongoconnector

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func init() { gateway.RegisterConnector(Connector{}) }

// dialect classifies the sessions' command texts.
var dialect = dbproxy.SQLDialect(mongodb.Dialect)

// connIDs numbers the client connections of the gateway (hello connectionId).
var connIDs atomic.Int64

// Connector serves "mongodb" sessions.
type Connector struct{}

// Type is "mongodb".
func (Connector) Type() string { return mongodb.TypeName }

// Kinds is stream only.
func (Connector) Kinds() []gateway.Kind { return []gateway.Kind{gateway.KindStream} }

// DialsTarget marks the connector as dialing through Session.Dial.
func (Connector) DialsTarget() {}

// FiltersOutput marks every reply document as passing the session's output
// filter, value by value (relay.go).
func (Connector) FiltersOutput() {}

var (
	errNoUsername      = errors.New("mongodb: username is not set")
	errNoAgentUsername = errors.New("mongodb: agent_username is not set")
)

// Serve logs in to the database with the session credential, then serves
// the client's messages until either side ends. A database the gateway
// cannot reach or log in to answers the client's first message with
// HostUnreachable and ends the session. A cancel of ctx is not an error.
func (Connector) Serve(ctx context.Context, s *gateway.Session) error {
	if s.Stream == nil {
		return errors.New("mongodb: remote forwards are not supported")
	}
	defer s.Stream.Close()
	defer context.AfterFunc(ctx, func() { _ = s.Stream.Close() })()
	cfg, err := resourceConfig(s.Resource)
	if err != nil {
		return err
	}
	h := gateway.HooksFrom(ctx)
	g := dbproxy.NewGuard(s, h, dbproxy.GuardConfig{Type: mongodb.TypeName, Dialect: dialect,
		Options: sqlclass.Options{SecretTables: cfg.GetSecretTables()}, Metrics: s.Metrics})
	defer g.Close()
	c := newSession(s, cfg, h, g)
	var up *upstream
	err = gateway.LoginWithRefetch(ctx, s, func(sec gateway.Secret) (lerr error) { // a refused password is refetched once
		up, lerr = c.dial(ctx, h.Limits != nil, sec)
		return lerr
	})
	if err != nil {
		c.unreachable()
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	up.readAhead()
	c.up = up
	defer up.close()
	defer context.AfterFunc(ctx, up.close)()
	err = c.loop(ctx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// resourceConfig is the validated config of a mongodb resource.
func resourceConfig(r gateway.Resource) (*mongodbv1.Config, error) {
	var cfg mongodbv1.Config
	if err := protojson.Unmarshal(r.Config, &cfg); err != nil {
		return nil, fmt.Errorf("mongodb: resource config: %w", err)
	}
	if err := mongodb.Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// dial logs in to the database with sec: as its username (an issued
// credential has one), else a person as the resource's username, an agent
// as its agent_username. A password needs the name (Ruling G20); a client
// certificate or an empty secret needs none. A refused login keeps
// matching gateway.ErrTargetAuth.
func (c *session) dial(ctx context.Context, agent bool, sec gateway.Secret) (*upstream, error) {
	user, missing := c.cfg.GetUsername(), errNoUsername
	if agent {
		user, missing = c.cfg.GetAgentUsername(), errNoAgentUsername
	}
	user = cmp.Or(sec.Username, user)
	if user == "" && len(sec.Value) > 0 && connector.CredentialKind(sec.Kind) != connector.CredentialClientCert {
		return nil, missing
	}
	up, err := dialUpstream(ctx, c.s.Dial, c.cfg, user, sec)
	if err != nil {
		failed := fmt.Errorf("mongodb: connection failed: %s", sec.Redact(err.Error()))
		if errors.Is(err, gateway.ErrTargetAuth) {
			return nil, targetAuth{failed}
		}
		return nil, failed
	}
	return up, nil
}

// unreachable answers the client's first message with HostUnreachable.
func (c *session) unreachable() {
	m, err := mongodb.ReadMessage(c.cr)
	if err != nil {
		return
	}
	if m.OpCode == mongodb.OpQuery {
		c.wbuf = mongodb.AppendOpReply(c.wbuf[:0], c.nextID(), m.RequestID, hostUnreachable(c.s.Resource.Name))
		_ = c.write(c.wbuf)
		return
	}
	_ = c.replyTo(m, hostUnreachable(c.s.Resource.Name))
}

// session is one client session: the client's stream and the database
// connection of the session's credential. One goroutine runs it.
type session struct {
	s      *gateway.Session
	cfg    *mongodbv1.Config
	h      gateway.SessionHooks
	g      *dbproxy.Guard
	up     *upstream
	cr     *bufio.Reader
	cw     *bufio.Writer
	connID int64
	reqID  int32 // of the gateway's own replies
	t0     time.Time
	wbuf   []byte // the gateway's replies
}

func newSession(s *gateway.Session, cfg *mongodbv1.Config, h gateway.SessionHooks, g *dbproxy.Guard) *session {
	return &session{s: s, cfg: cfg, h: h, g: g, connID: connIDs.Add(1), t0: time.Now(),
		cr: bufio.NewReaderSize(s.Stream, bufSize), cw: bufio.NewWriterSize(s.Stream, bufSize)}
}

func (c *session) nextID() int32 {
	c.reqID++
	return c.reqID
}

// write sends p to the client.
func (c *session) write(p []byte) error {
	if _, err := c.cw.Write(p); err != nil {
		return err
	}
	return c.cw.Flush()
}

// replyTo answers message m with body; a message with moreToCome gets no reply.
func (c *session) replyTo(m mongodb.Message, body []byte) error {
	if m.Flags&mongodb.MoreToCome != 0 {
		return nil
	}
	c.wbuf = mongodb.AppendMsg(c.wbuf[:0], c.nextID(), m.RequestID, 0, body)
	return c.write(c.wbuf)
}
