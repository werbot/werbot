package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/dbq"
)

// AppTokenTTL is how long a token of OpenAppToken lasts at most.
const AppTokenTTL = time.Hour

// TokenTypes are the resource types whose clients cannot sign in with a
// browser: OpenAppToken gives them a token, OpenApp has no login for them.
var TokenTypes = []string{"kubernetes", "docker", "podman"}

var (
	errTokenAgent = fmt.Errorf("agents get no app token: %w", apperr.ErrPermissionDenied)
	errTokenEnded = fmt.Errorf("the session of the caller has ended: %w", apperr.ErrUnauthenticated)
)

// AppToken is the token of a new app session, for the caller only and never for
// a log, when it ends and the origin of the application that takes it.
type AppToken struct {
	Token     string
	ExpiresAt time.Time
	URL       string
}

// browserApp refuses a type that people do not open in a browser.
func browserApp(typ string) error {
	if slices.Contains(TokenTypes, typ) {
		return fmt.Errorf("open %s with werbot kube login: %w", typ, apperr.ErrInvalidArgument)
	}
	return httpApp(typ)
}

// tokenApp refuses a type that is not one of TokenTypes.
func tokenApp(typ string) error {
	if !slices.Contains(TokenTypes, typ) {
		return fmt.Errorf("resource type %s does not use app tokens: %w", typ, apperr.ErrInvalidArgument)
	}
	return nil
}

// OpenAppToken opens an app session of p, whose access the caller checked, for
// a resource of TokenTypes and returns its token, stored only as a hash. It
// belongs to p's browser or CLI session and ends with it, after AppTokenTTL or
// after the resource's max_duration. An agent gets none. Audit app.open.
func (s *Service) OpenAppToken(ctx context.Context, p principal.Principal, resourceID uuid.UUID) (AppToken, error) {
	if p.IsAgent() {
		return AppToken{}, errTokenAgent
	}
	out := AppToken{Token: randomToken()}
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		q := dbq.New(tx)
		if out.URL, _, err = appOrigin(ctx, q, p.OrgID, resourceID, tokenApp); err != nil {
			return err
		}
		in := dbq.InsertIssuedAppSessionParams{TokenHash: hashOf(out.Token), MaxSecs: AppTokenTTL.Seconds(),
			OrgID: p.OrgID, UserID: p.UserID, ResourceID: resourceID}
		if p.AuthMethod == principal.AuthMethodCookie {
			in.UserSessionID = &p.SessionID
		} else {
			in.CliSessionID = &p.CLISessionID
		}
		row, err := q.InsertIssuedAppSession(ctx, in)
		if errors.Is(err, pgx.ErrNoRows) {
			return errTokenEnded
		}
		if err != nil {
			return err
		}
		out.ExpiresAt = row.ExpiresAt
		if err := q.DeleteStaleAppSessions(ctx, p.OrgID); err != nil {
			return err
		}
		return auditAppOpen(ctx, tx, p, resourceID, map[string]any{"resource_id": resourceID.String(), "mode": "token"})
	})
	if err != nil {
		return AppToken{}, err
	}
	return out, nil
}
