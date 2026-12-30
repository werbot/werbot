package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/spf13/cobra"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
)

// newOrgCommand is werbot org: the organizations of your account and the one the CLI works in.
func newOrgCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{Use: "org", Short: "List your organizations and switch between them"}
	cmd.AddCommand(orgListCommand(env), orgSwitchCommand(env))
	return cmd
}

// orgJSON is one organization of `werbot org list --json`.
type orgJSON struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Role    string `json:"role"`
	State   string `json:"state"`
	Current bool   `json:"current"`
}

// roleLabel is "owner", "admin" or "member".
func roleLabel(r werbotv1.Role) string {
	return strings.ToLower(strings.TrimPrefix(r.String(), "ROLE_"))
}

func listOrgs(cmd *cobra.Command, p *clientauth.Profile) (*werbotv1.ListMyOrganizationsResponse, error) {
	res, err := werbotv1connect.NewAuthServiceClient(p.HTTPClient(), p.Server).
		ListMyOrganizations(cmd.Context(), connect.NewRequest(&werbotv1.ListMyOrganizationsRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func orgListCommand(env Env) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "list", Short: "List the organizations you belong to", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, p, err := loadProfile(env)
			if err != nil {
				return err
			}
			res, err := listOrgs(cmd, p)
			if err != nil {
				return err
			}
			if res.GetRestricted() {
				_, _ = fmt.Fprintln(env.Stderr, restrictedNote)
			}
			orgs := make([]orgJSON, 0, len(res.GetOrganizations()))
			for _, o := range res.GetOrganizations() {
				orgs = append(orgs, orgJSON{o.GetId(), o.GetName(), roleLabel(o.GetRole()), o.GetState(), o.GetId() == p.OrgID.String()})
			}
			if asJSON {
				return writeJSON(env.Stdout, map[string]any{"organizations": orgs, "restricted": res.GetRestricted()})
			}
			w := tabwriter.NewWriter(env.Stdout, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "\tID\tNAME\tROLE")
			for _, o := range orgs {
				mark := ""
				if o.Current {
					mark = "*"
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", mark, o.ID, printable(o.Name), o.Role)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print one JSON document instead of a table")
	return cmd
}

const restrictedNote = "This session is restricted to its organization; run werbot login --org <name|id> to open another."

func orgSwitchCommand(env Env) *cobra.Command {
	var device bool
	cmd := &cobra.Command{
		Use: "switch <name|id> [--device]", Short: "Log in again to another of your organizations", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			home, p, err := loadProfile(env)
			if err != nil {
				return err
			}
			res, err := listOrgs(cmd, p)
			if err != nil {
				return err
			}
			target, err := findOrg(res, args[0])
			if err != nil {
				return err
			}
			if target.GetId() == p.OrgID.String() {
				_, err = fmt.Fprintf(env.Stdout, "Already in organization %q\n", target.GetName())
				return err
			}
			// Login revokes the previous refresh token only after the new login succeeded.
			opts := clientauth.LoginOptions{Out: env.Stdout, OpenBrowser: env.OpenBrowser, Device: device, Org: target.GetId()}
			if p, err = clientauth.Login(cmd.Context(), home, p.Server, opts); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(env.Stdout, "Switched to organization %q on %s\n", target.GetName(), p.Server); err != nil {
				return err
			}
			if _, err := p.Signer(cmd.Context(), home); err != nil { // a printed ssh config works at once
				return fmt.Errorf("the switch is done, but there is no ssh certificate yet; run werbot status to get one: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&device, "device", false, "log in with a code entered in a browser on another device")
	return cmd
}

// findOrg picks the organization arg names, as the server reads --org
// (clientauth.OrgMatches). A name shared by several organizations is ambiguous.
func findOrg(res *werbotv1.ListMyOrganizationsResponse, arg string) (*werbotv1.MyOrganization, error) {
	var found []*werbotv1.MyOrganization
	for _, o := range res.GetOrganizations() {
		if id, err := uuid.Parse(o.GetId()); err == nil && clientauth.OrgMatches(arg, id, o.GetName()) {
			found = append(found, o)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		if res.GetRestricted() {
			return nil, fmt.Errorf("not a member of organization %q; this session is restricted to its organization, run werbot login --org <name|id> to open another", arg)
		}
		return nil, fmt.Errorf("not a member of organization %q", arg)
	}
	return nil, fmt.Errorf("organization name %q is ambiguous, use the id", arg)
}
