package mysqlconnector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/server"
	"google.golang.org/protobuf/encoding/protojson"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	connmysql "github.com/werbot/werbot/internal/connector/mysql"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func init() { gateway.RegisterConnector(Connector{}) }

// sqlDialect classifies the sessions' texts; tests replace it.
var sqlDialect = dbproxy.SQLDialect(sqlclass.MySQL)

// Connector serves "mysql" sessions (MySQL and MariaDB).
type Connector struct{}

// Type is "mysql".
func (Connector) Type() string { return connmysql.TypeName }

// Kinds is stream only.
func (Connector) Kinds() []gateway.Kind { return []gateway.Kind{gateway.KindStream} }

// DialsTarget marks the connector as dialing through Session.Dial.
func (Connector) DialsTarget() {}

// FiltersOutput marks the connector as passing its rows and the database's
// error texts through the session's output filter.
func (Connector) FiltersOutput() {}

// Serve logs the client in (any user, no password), logs in to the
// database with the session credential before the client reads OK, then
// checks every client command and relays the database's replies until
// either side ends. A cancel of ctx is not an error.
func (Connector) Serve(ctx context.Context, s *gateway.Session) error {
	if s.Stream == nil {
		return errors.New("mysql: remote forwards are not supported")
	}
	defer s.Stream.Close()
	cfg, err := resourceConfig(s.Resource)
	if err != nil {
		return err
	}
	h := gateway.HooksFrom(ctx)
	g := dbproxy.NewGuard(s, h, dbproxy.GuardConfig{Type: connmysql.TypeName, Dialect: sqlDialect,
		Options: sqlclass.Options{SecretTables: slices.Concat(cfg.GetSecretTables(), []string{"mysql.*"})}, QualifyTables: true, Metrics: s.Metrics})
	defer g.Close()
	c := newSession(s, cfg, h, g)
	defer c.closeDB()
	defer c.unregister()
	_, err = accept(ctx, s, cfg.GetDatabase(), func(db string) error { return c.handshakeDB(ctx, db) },
		func(sc *server.Conn, db string) error {
			err := c.login(ctx, sc.Capability(), sc.Charset(), db)
			if err == nil { // before the client reads OK: its Ctrl-C finds the session
				c.register(sc.ConnectionID())
			}
			return err
		})
	if err == nil {
		stop := context.AfterFunc(ctx, func() { _ = s.Stream.Close(); c.closeDB() })
		defer stop()
		err = c.loop(ctx)
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// resourceConfig is the validated config of a mysql resource.
func resourceConfig(r gateway.Resource) (*mysqlv1.Config, error) {
	var cfg mysqlv1.Config
	if err := protojson.Unmarshal(r.Config, &cfg); err != nil {
		return nil, fmt.Errorf("mysql: resource config: %w", err)
	}
	if err := connmysql.Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var errNoAgentUsername = errors.New("mysql: agent_username is not set")

// login connects the session to database db with the session credential,
// mirroring the client's capabilities caps and collation: as its username
// (an issued credential has one), else a person as the resource's
// username, an agent (limits set) as its agent_username; an agent's
// session is read-only with its statement timeout; a filtered session's
// login drops CLIENT_SESSION_TRACK. Then it reads the lexing state. A
// refused credential is refetched once (gateway.LoginWithRefetch). The
// whole login, refetch and setup included, has dialTimeout.
func (c *session) login(ctx context.Context, caps uint32, collation uint8, db string) error {
	user := c.cfg.GetUsername()
	if c.h.Limits != nil {
		if user = c.cfg.GetAgentUsername(); cmp.Or(c.s.Secret.Username, user) == "" {
			return errNoAgentUsername
		}
	}
	if c.h.Filter != nil { // its OK packets' session state is not filtered (Ruling T4-pre)
		caps &^= mysql.CLIENT_SESSION_TRACK
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	c.acct = dbLogin{User: user, DB: db, Caps: caps, Collation: collation}
	var cl *client.Conn
	err := gateway.LoginWithRefetch(ctx, c.s, func(secret gateway.Secret) error {
		c.acct.Secret, c.acct.User = secret, cmp.Or(secret.Username, user)
		var err error
		cl, err = dialDB(ctx, c.s.Dial, c.cfg, c.acct)
		return targetAuth(err)
	})
	if err != nil {
		return err
	}
	c.db, c.dbName = newDBSide(cl), db
	stop := context.AfterFunc(ctx, c.closeDB) // the setup reads have no deadline of their own
	if c.h.Limits != nil {
		err = c.db.agentSetup(c.h.Limits.StatementTimeout)
	}
	if err == nil {
		err = c.relex()
	}
	if !stop() {
		return fmt.Errorf("mysql: session setup: %w", ctx.Err())
	}
	return err
}

// closeDB closes the database side, once there is one. It closes the
// network connection itself: safe while the loop reads or writes it.
func (c *session) closeDB() {
	if c.db != nil {
		c.db.close()
	}
}
