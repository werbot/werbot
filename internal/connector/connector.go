// Package connector is the registry of resource types, shared by server and gateway.
package connector

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
)

// Category groups resource types in the UI.
type Category string

// Resource categories.
const (
	CategoryServers      Category = "servers"
	CategoryDatabases    Category = "databases"
	CategoryApplications Category = "applications"
	CategoryDesktops     Category = "desktops"
	CategoryContainers   Category = "containers"
	CategoryClouds       Category = "clouds"
)

// Categories are all resource categories; read only.
var Categories = []Category{CategoryServers, CategoryDatabases, CategoryApplications, CategoryDesktops, CategoryContainers, CategoryClouds}

// CredentialKind is a kind of secret a type accepts.
type CredentialKind string

// Credential kinds.
const (
	CredentialPassword   CredentialKind = "password"
	CredentialPrivateKey CredentialKind = "private_key"
	CredentialClientCert CredentialKind = "client_cert" // PEM certificate and key in one value
	CredentialAPIKey     CredentialKind = "api_key"     // printable ASCII token, sent as an Authorization header
	// CredentialHeaders is a JSON object of HTTP header names and values sent upstream (mcp).
	CredentialHeaders CredentialKind = "headers"
	// CredentialOAuthClientSecret is the secret of a registered OAuth client; it never leaves the server (mcp).
	CredentialOAuthClientSecret CredentialKind = "oauth_client_secret" //nolint:gosec // a kind name, not a secret
	// CredentialSSHCA stores no value: the gateway signs in with a session key
	// and a short-lived certificate of the organization's target CA (ssh).
	CredentialSSHCA CredentialKind = "ssh_ca"
	// CredentialBasic is a JSON object {username, password} sent upstream as HTTP Basic (site).
	CredentialBasic CredentialKind = "basic"
	// CredentialCookie is a Cookie header value whose pairs the gateway sets upstream (site).
	CredentialCookie CredentialKind = "cookie"
	// CredentialKubeconfig is a kubeconfig file with an embedded token or client certificate (kubernetes).
	CredentialKubeconfig CredentialKind = "kubeconfig"
)

// Recording formats of a type: asciicast for terminals, querylog (NDJSON, one
// line per database operation).
const (
	RecordAsciicast = "asciicast"
	RecordQuerylog  = "querylog"
)

// Kind is a session kind served by the gateway connector of a type.
type Kind string

// Session kinds.
const (
	KindTerminal Kind = "terminal"
	KindExec     Kind = "exec"
	KindStream   Kind = "stream"
	KindDatagram Kind = "datagram"
	KindHTTP     Kind = "http"
)

// allowedKinds grows together with the gateway entry of a new kind.
var allowedKinds = []Kind{KindTerminal, KindExec, KindStream, KindDatagram, KindHTTP}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Type describes a resource type.
type Type struct {
	Name         string
	Category     Category
	NewConfig    func() proto.Message
	Validate     func(proto.Message) error // may normalize the message (defaults)
	Credentials  []CredentialKind
	Actions      []string
	Level        string                           // "L1" | "L2" | "L3"
	Kinds        []Kind                           // empty: no gateway session, so no pool and no health check
	Recorded     []Kind                           // ⊆ Kinds: kinds whose sessions are recorded
	RecordFormat string                           // RecordAsciicast (default) or RecordQuerylog
	Endpoint     func(cfg proto.Message) Endpoint // required when Kinds has stream or datagram
	// ReadonlyPrimary: the agent_readonly check of the type also reads the
	// primary credential.
	ReadonlyPrimary bool
	// PrimaryCheck: the resource check of the type uses the primary credential,
	// whatever the agent_readonly status is.
	PrimaryCheck bool
	// AgentPrimary: agents use the primary credential, not the agent_readonly
	// one, because every query is checked at L3; it requires a query action.
	AgentPrimary bool
	// QueryContext are the context fields of the query action besides the
	// shared ones: name to Cedar type (String, Bool, Long or Set<String>).
	QueryContext map[string]string
}

var (
	mu       sync.RWMutex
	registry map[string]Type
)

// Register adds a type; it panics on a duplicate or an invalid definition.
func Register(t Type) {
	t.RecordFormat = cmp.Or(t.RecordFormat, RecordAsciicast)
	check(t)
	mu.Lock()
	defer mu.Unlock()
	if registry == nil {
		registry = map[string]Type{}
	}
	if _, dup := registry[t.Name]; dup {
		panic(fmt.Sprintf("connector: type %q already registered", t.Name))
	}
	registry[t.Name] = t
}

func check(t Type) {
	bad := func(msg string) { panic(fmt.Sprintf("connector: type %q: %s", t.Name, msg)) }
	switch {
	case !nameRe.MatchString(t.Name):
		bad("invalid name")
	case t.NewConfig == nil || t.Validate == nil:
		bad("NewConfig and Validate are required")
	case len(t.Actions) == 0:
		bad("no actions")
	}
	for _, k := range t.Kinds {
		if !slices.Contains(allowedKinds, k) {
			bad(fmt.Sprintf("unknown kind %q", k))
		}
	}
	if hasDup(t.Kinds) || hasDup(t.Recorded) {
		bad("duplicate kind")
	}
	for _, k := range t.Recorded {
		if !slices.Contains(t.Kinds, k) {
			bad(fmt.Sprintf("recorded kind %q not in Kinds", k))
		}
	}
	if t.Endpoint == nil && (slices.Contains(t.Kinds, KindStream) || slices.Contains(t.Kinds, KindDatagram)) {
		bad("Endpoint is required for stream and datagram kinds")
	}
	if msg := checkActions(t); msg != "" {
		bad(msg)
	}
}

// checkActions returns why the actions of t are invalid; "" if they are
// valid. Every action has the "<name>." prefix, and a type with the terminal
// kind declares "<name>.shell".
func checkActions(t Type) string {
	for _, a := range t.Actions {
		if !strings.HasPrefix(a, t.Name+".") {
			return fmt.Sprintf("action %q lacks prefix %q", a, t.Name+".")
		}
	}
	if slices.Contains(t.Kinds, KindTerminal) && !slices.Contains(t.Actions, t.Name+".shell") {
		return fmt.Sprintf("terminal kind needs action %q", t.Name+".shell")
	}
	return cmp.Or(checkKindless(t), checkRecordFormat(t), checkQuery(t))
}

// checkKindless returns why t, a type without kinds, is invalid; "" if it is
// valid or has kinds. What only a gateway session reads must be empty.
func checkKindless(t Type) string {
	if len(t.Kinds) == 0 && (t.Endpoint != nil || len(t.QueryContext) > 0 || t.AgentPrimary) {
		return "a type without kinds has no Endpoint, QueryContext or AgentPrimary"
	}
	return ""
}

func checkRecordFormat(t Type) string {
	if t.RecordFormat != RecordAsciicast && t.RecordFormat != RecordQuerylog {
		return fmt.Sprintf("unknown record format %q", t.RecordFormat)
	}
	return ""
}

func hasDup(ks []Kind) bool {
	for i, k := range ks {
		if slices.Contains(ks[:i], k) {
			return true
		}
	}
	return false
}

// Lookup returns the registered type by name.
func Lookup(name string) (Type, bool) {
	mu.RLock()
	defer mu.RUnlock()
	t, ok := registry[name]
	return t, ok
}

// Types returns a copy sorted by Name.
func Types() []Type {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Type, 0, len(registry))
	for _, t := range registry {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b Type) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// ExecAction returns the first action of t that runs a command ("<name>.exec").
func (t Type) ExecAction() (string, bool) {
	for _, a := range t.Actions {
		if strings.HasSuffix(a, ".exec") {
			return a, true
		}
	}
	return "", false
}

// ChildExec reports a type whose commands run only in child sessions: it has an
// exec action, but its own sessions are of other kinds. Nobody knows the home and
// the working folder of such a command, and agents run none.
func (t Type) ChildExec() bool {
	_, exec := t.ExecAction()
	return exec && len(t.Kinds) > 0 && !slices.Contains(t.Kinds, KindExec)
}

// ShellAction returns the action of t that opens a terminal without a
// command ("<name>.shell"); "" and false when t has none.
func (t Type) ShellAction() (string, bool) {
	if a := t.Name + ".shell"; slices.Contains(t.Actions, a) {
		return a, true
	}
	return "", false
}

// SFTPCommand is the session command of an SFTP subsystem session; its
// action is the type's SFTPAction.
const SFTPCommand = "internal:sftp"

// SFTPAction returns the action of t that runs one SFTP operation
// ("<name>.sftp"); "" and false when t has none.
func (t Type) SFTPAction() (string, bool) {
	if a := t.Name + ".sftp"; slices.Contains(t.Actions, a) {
		return a, true
	}
	return "", false
}

// QueryAction returns the action of t that runs one database query
// ("<name>.query"); "" and false when t has none.
func (t Type) QueryAction() (string, bool) {
	if a := t.Name + ".query"; slices.Contains(t.Actions, a) {
		return a, true
	}
	return "", false
}

// CallAction returns the action of t that calls one tool ("<name>.call");
// "" and false when t has none.
func (t Type) CallAction() (string, bool) {
	if a := t.Name + ".call"; slices.Contains(t.Actions, a) {
		return a, true
	}
	return "", false
}
