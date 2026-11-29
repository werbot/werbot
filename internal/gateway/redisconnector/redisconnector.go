package redisconnector

import (
	"context"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/encoding/protojson"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

func init() { gateway.RegisterConnector(Connector{}) }

// dialect classifies the sessions' command texts.
var dialect = dbproxy.SQLDialect(connredis.Dialect)

// Connector serves "redis" sessions (RESP2 and RESP3).
type Connector struct{}

// Type is "redis".
func (Connector) Type() string { return connredis.TypeName }

// Kinds is stream only.
func (Connector) Kinds() []gateway.Kind { return []gateway.Kind{gateway.KindStream} }

// DialsTarget marks the connector as dialing through Session.Dial.
func (Connector) DialsTarget() {}

var errNoAgentUsername = errors.New("redis: agent_username is not set")

// Serve logs in to the database with the session credential, then checks
// every client command and relays the database's replies in order until
// either side ends. A login that fails sends the client the gateway's
// error at once, then ends the session. A cancel of ctx is not an error.
func (Connector) Serve(ctx context.Context, s *gateway.Session) error {
	if s.Stream == nil {
		return errors.New("redis: remote forwards are not supported")
	}
	defer s.Stream.Close()
	cfg, err := resourceConfig(s.Resource)
	if err != nil {
		return err
	}
	h := gateway.HooksFrom(ctx)
	db, err := connect(ctx, s, cfg, h)
	if err != nil {
		_, _ = io.WriteString(s.Stream, "-ERR "+connectFailed(s)+"\r\n")
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	g := dbproxy.NewGuard(s, h, dbproxy.GuardConfig{Type: connredis.TypeName, Dialect: dialect, Metrics: s.Metrics})
	defer g.Close()
	err = newSession(s, cfg, h, g, db).serve(ctx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// connect logs the session in: a person as the resource's username, an
// agent (limits set) as its agent_username.
func connect(ctx context.Context, s *gateway.Session, cfg *redisv1.Config, h gateway.SessionHooks) (*dbConn, error) {
	user := cfg.GetUsername()
	if h.Limits != nil {
		if user = cfg.GetAgentUsername(); user == "" {
			return nil, errNoAgentUsername
		}
	}
	return dialDB(ctx, s.Dial, cfg, login{user: user, secret: s.Secret})
}

// resourceConfig is the validated config of a redis resource.
func resourceConfig(r gateway.Resource) (*redisv1.Config, error) {
	var cfg redisv1.Config
	if err := protojson.Unmarshal(r.Config, &cfg); err != nil {
		return nil, fmt.Errorf("redis: resource config: %w", err)
	}
	if err := connredis.Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// connectFailed is the client's text of a failed login to the database: it
// names the resource only, never an address, a TLS detail or a credential.
func connectFailed(s *gateway.Session) string {
	return "werbot: connection to " + s.Resource.Name + " failed"
}
