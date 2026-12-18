package credential

import (
	"context"
	"fmt"
	"regexp"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential/dbq"
)

// adminUsername is the login name of the admin slot: up to 128 characters
// that database role names accept; callers still quote it (G14).
var adminUsername = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@$-]{0,127}$`)

var errAdminUsername = invalid("admin credential requires a username")

// SetAdmin stores the admin credential of a resource: its login name and
// either value (sealed, as Set) or ref (checked, as SetRef), exactly one, of
// a kind the resource type takes (checked by write).
func (s *Service) SetAdmin(ctx context.Context, orgID, resourceID uuid.UUID, username string, kind connector.CredentialKind, value []byte, ref string) error {
	switch {
	case username == "":
		return errAdminUsername
	case !adminUsername.MatchString(username):
		return invalid("admin username must be 1 to 128 letters, digits or _.@$- and start with a letter, digit or _")
	case (len(value) == 0) == (ref == ""):
		return invalid("admin credential needs exactly one of a value and a ref")
	}
	arg := dbq.UpsertCredentialParams{OrgID: orgID, ResourceID: resourceID, Kind: string(kind), Slot: SlotAdmin, Username: username}
	if ref != "" {
		return s.setRef(ctx, arg, ref)
	}
	return s.setValue(ctx, arg, value)
}

// typeAccepts refuses kind unless the resource type typ takes it.
func typeAccepts(typ string, kind connector.CredentialKind) error {
	if t, _ := connector.Lookup(typ); !slices.Contains(t.Credentials, kind) {
		return invalid(fmt.Sprintf("credential kind %q is not accepted by type %q", kind, typ))
	}
	return nil
}

// Admins returns the kind and the login name of the admin slot per
// resource; a resource without an admin credential has no key. Only rows of
// orgID are read.
func (s *Service) Admins(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID) (map[uuid.UUID]connector.CredentialKind, map[uuid.UUID]string, error) {
	kinds, names := map[uuid.UUID]connector.CredentialKind{}, map[uuid.UUID]string{}
	err := s.tx(ctx, orgID, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.ListCredentialAdmins(ctx, dbq.ListCredentialAdminsParams{OrgID: orgID, ResourceIds: resourceIDs})
		for _, r := range rows {
			kinds[r.ResourceID], names[r.ResourceID] = connector.CredentialKind(r.Kind), r.Username
		}
		return err
	})
	return kinds, names, err
}
