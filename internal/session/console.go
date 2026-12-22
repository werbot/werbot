package session

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	"github.com/werbot/werbot/internal/connector/console"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/session/dbq"
)

// Where a console opens that nobody asked a sign-in for: the RelayState of
// Google Cloud, and the portal that a tenant id or domain completes.
const (
	gcpHome     = "https://console.cloud.google/"
	azurePortal = "https://portal.azure.com/"
)

var (
	errConsoleBrowser    = fmt.Errorf("a console needs a browser session: %w", apperr.ErrPermissionDenied)
	errConsoleSession    = fmt.Errorf("the browser session has ended: %w", apperr.ErrUnauthenticated)
	errConsoleRequest    = fmt.Errorf("invalid in_response_to: %w", apperr.ErrInvalidArgument)
	errConsoleRelay      = fmt.Errorf("invalid relay_state: %w", apperr.ErrInvalidArgument)
	errConsoleEmail      = fmt.Errorf("user has no email: %w", apperr.ErrFailedPrecondition)
	errConsoleUnverified = fmt.Errorf(`your email is not verified: use "Forgot password?" on the sign-in page once, or sign in through an identity provider that verifies it: %w`, apperr.ErrFailedPrecondition)
	errConsoleValue      = fmt.Errorf("a value of the sign-in, such as a name or team name, has a character that SAML does not allow: %w", apperr.ErrFailedPrecondition)
)

// ConsoleAccess decides whether p may open a console from ip now. No gateway
// follows a console, so every rule of the policy has to hold here, a second
// factor included. A resource p may not use is apperr.ErrNotFound.
type ConsoleAccess interface {
	CheckConsole(ctx context.Context, p principal.Principal, resourceID uuid.UUID, ip netip.Addr) error
}

// ConsoleUser is what an assertion may tell about a user; Groups are the names
// of the user's teams.
type ConsoleUser struct {
	Email, Name   string
	EmailVerified bool
	Groups        []string
}

// ConsoleUsers reads a member of an organization.
type ConsoleUsers interface {
	ConsoleUser(ctx context.Context, orgID, userID uuid.UUID) (ConsoleUser, error)
}

// ConsoleTarget opens a console: the browser goes to URL or, when it is empty,
// posts SAMLResponse (base64) and RelayState to ACSURL. SAMLResponse signs the
// user in: it is for the caller only, never for a log.
type ConsoleTarget struct {
	URL                              string
	ACSURL, SAMLResponse, RelayState string
}

// consoleConfig is what the configs of the console types share.
type consoleConfig interface {
	proto.Message
	GetSpEntityId() string
	GetAcsUrl() string
	GetNameIdFormat() string
	GetAttributes() map[string]string
}

// OpenConsole signs p in to the console resourceID. Only a browser session
// may: another token must not turn into a sign-in to a cloud. inResponseTo and
// relayState are those of the service provider's request, both empty when the
// sign-in starts here; Azure starts it itself, so then its portal is only
// opened. A console that knows people by email needs a verified one
// (checkConsoleEmail). The assertion goes to the address registered in the
// resource. Audit idp.saml.assertion.
func (i *IdP) OpenConsole(ctx context.Context, p principal.Principal, resourceID uuid.UUID, inResponseTo, relayState string) (ConsoleTarget, error) {
	if err := checkConsoleCall(p, inResponseTo, relayState); err != nil {
		return ConsoleTarget{}, err
	}
	// first of all: whoever may not use the resource learns nothing about it
	if err := i.cfg.Access.CheckConsole(ctx, p, resourceID, clientip.From(ctx)); err != nil {
		return ConsoleTarget{}, err
	}
	cfg, err := i.console(ctx, p.OrgID, resourceID)
	if err != nil {
		return ConsoleTarget{}, err
	}
	user, err := i.cfg.Users.ConsoleUser(ctx, p.OrgID, p.UserID)
	if err != nil {
		return ConsoleTarget{}, err
	}
	// before the address of the portal too: from there Microsoft asks for the assertion
	if err := checkConsoleEmail(cfg, user); err != nil {
		return ConsoleTarget{}, err
	}
	if inResponseTo == "" {
		if azure, ok := cfg.(*azureportalv1.Config); ok {
			return ConsoleTarget{URL: azurePortal + azure.GetTenantId()}, nil
		}
		relayState = gcpHome
	}
	a := consoleAssertion(cfg, p, user)
	a.InResponseTo = inResponseTo
	doc, err := i.assert(ctx, p, resourceID, a)
	if err != nil {
		return ConsoleTarget{}, err
	}
	return ConsoleTarget{ACSURL: cfg.GetAcsUrl(), SAMLResponse: base64.StdEncoding.EncodeToString(doc), RelayState: relayState}, nil
}

// checkConsoleCall refuses a caller without a browser session and a request
// that no service provider could have sent.
func checkConsoleCall(p principal.Principal, inResponseTo, relayState string) error {
	switch {
	case p.IsAgent() || p.AuthMethod != principal.AuthMethodCookie || p.SessionID == uuid.Nil:
		return errConsoleBrowser
	case inResponseTo != "" && !samlidp.ValidID(inResponseTo):
		return errConsoleRequest
	case inResponseTo == "" && relayState != "", !samlidp.ValidRelayState(relayState):
		return errConsoleRelay
	}
	return nil
}

// console is the config of a console of orgID; any other resource is not found.
func (i *IdP) console(ctx context.Context, orgID, resourceID uuid.UUID) (cfg consoleConfig, err error) {
	var row dbq.ConsoleResourceRow
	err = dbx.ReadInOrg(i.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = dbq.New(r).ConsoleResource(ctx, dbq.ConsoleResourceParams{ID: resourceID, OrgID: orgID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errAppNotFound
	}
	if err != nil {
		return nil, err
	}
	switch row.Type {
	case "gcp_console":
		cfg = &gcpconsolev1.Config{}
	case "azure_portal":
		cfg = &azureportalv1.Config{}
	default:
		return nil, errAppNotFound
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(row.Config, cfg); err != nil {
		// the error of the parser may describe the config
		return nil, fmt.Errorf("the config of console %s cannot be read", resourceID)
	}
	return cfg, nil
}

// checkConsoleEmail refuses a console that knows people by email while user has
// no verified one: anybody may write the address of another person into their
// profile. Azure goes by the email whatever its config sends.
func checkConsoleEmail(cfg consoleConfig, user ConsoleUser) error {
	_, azure := cfg.(*azureportalv1.Config)
	switch {
	case !azure && cfg.GetNameIdFormat() != console.NameIDEmail:
		return nil
	case user.Email == "":
		return errConsoleEmail
	case !user.EmailVerified:
		return errConsoleUnverified
	}
	return nil
}

// assert is the response with a that signs p in to the console resourceID,
// audited in the transaction that finds p's browser session live.
func (i *IdP) assert(ctx context.Context, p principal.Principal, resourceID uuid.UUID, a samlidp.Assertion) (doc []byte, err error) {
	a.Issuer = i.address(p.OrgID, "metadata")
	// read before the transaction: it takes a connection of its own
	key, err := i.Key(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	err = dbx.InOrg(ctx, i.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		a.AuthnAt, err = dbq.New(tx).BrowserSessionStart(ctx, dbq.BrowserSessionStartParams{ID: p.SessionID, OrgID: p.OrgID, UserID: p.UserID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errConsoleSession
		}
		if err != nil {
			return err
		}
		a.Now = time.Now()
		if doc, err = samlidp.Response(key, a); err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "idp.saml.assertion",
			TargetType: "resource", TargetID: resourceID.String(), IP: clientip.From(ctx),
			Data: map[string]any{"sp": a.Audience, "acs_url": a.ACSURL, "resource_id": resourceID.String()},
		})
	})
	if errors.Is(err, samlidp.ErrValue) {
		slog.WarnContext(ctx, "session: a console did not open, a value has a character that SAML does not allow",
			"resource_id", resourceID.String(), "user_id", p.UserID.String())
		err = errConsoleValue
	}
	if err != nil {
		return nil, err
	}
	return doc, nil
}

// consoleAssertion says who p is to the service provider of cfg: a name of the
// emailAddress format is the email, any other the user id.
func consoleAssertion(cfg consoleConfig, p principal.Principal, user ConsoleUser) samlidp.Assertion {
	a := samlidp.Assertion{Audience: cfg.GetSpEntityId(), ACSURL: cfg.GetAcsUrl(), NameID: p.UserID.String(), NameIDFormat: cfg.GetNameIdFormat(),
		Attributes: consoleAttributes(cfg.GetAttributes(), p, user)}
	if a.NameIDFormat == console.NameIDEmail {
		a.NameID = user.Email
	}
	return a
}

// consoleAttributes are the attributes of p by name: sources maps each name to
// one of console.Sources. A fact the user does not have is left out.
func consoleAttributes(sources map[string]string, p principal.Principal, user ConsoleUser) []samlidp.Attribute {
	facts := map[string][]string{"email": {user.Email}, "name": {user.Name}, "groups": user.Groups,
		"user_id": {p.UserID.String()}, "org_id": {p.OrgID.String()}}
	var out []samlidp.Attribute
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		if values := facts[sources[name]]; len(values) > 0 && values[0] != "" {
			out = append(out, samlidp.Attribute{Name: name, Values: values})
		}
	}
	return out
}
