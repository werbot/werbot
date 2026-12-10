// Package gateway holds the session types the core hands to module hooks on
// a gateway (sdk.CredentialIssuer, sdk.SessionGate). It imports only the standard library
// and github.com/google/uuid; its surface is frozen in v1.
package gateway

import (
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// Secret is a resource credential. It is never logged: LogValue redacts it.
type Secret struct {
	Kind     string // a credential kind: "password", "private_key", ...
	Value    []byte
	Username string // the login name; "": the one of the resource config
}

// LogValue keeps the credential out of logs.
func (Secret) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Resource is the resource of a session.
type Resource struct {
	ID          uuid.UUID
	Name, Type  string
	Config      []byte        // protojson of the connector config
	MaxDuration time.Duration // the session length limit; 0: none
	Category    string        // the category of Type: "servers", "databases", ...
	Kinds       []string      // the session kinds Type serves: KindTerminal, ...
}

// User is who opened the session.
type User struct {
	ID    uuid.UUID
	Login string
	Agent *uuid.UUID // the agent of an agent's session; nil: a person
}

// Session is a session the gateway opens.
type Session struct {
	ID       uuid.UUID
	Kind     string // KindTerminal, KindExec, KindStream or KindDatagram
	User     User
	Resource Resource
	Secret   Secret
}
