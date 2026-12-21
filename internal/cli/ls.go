package cli

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
)

// listResources lists the resources the profile's user can open or request.
func listResources(ctx context.Context, p *clientauth.Profile) ([]*werbotv1.AccessibleResource, error) {
	res, err := werbotv1connect.NewResourceServiceClient(p.HTTPClient(), p.Server).
		ListAccessibleResources(ctx, connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetResources(), nil
}

// accessible lists the resources the profile's user can open right now.
func accessible(ctx context.Context, p *clientauth.Profile) ([]*werbotv1.AccessibleResource, error) {
	rs, err := listResources(ctx, p)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rs, func(r *werbotv1.AccessibleResource) bool { return !r.GetAllowed() }), nil
}

// lsJSON is one resource of `werbot ls --json`.
type lsJSON struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Kinds       []string `json:"kinds"`
	Gateway     string   `json:"gateway"`
	Access      string   `json:"access"`
	Requestable bool     `json:"requestable"`
}

// accessLabel is "yes" for a resource that can be opened now, else "request".
func accessLabel(r *werbotv1.AccessibleResource) string {
	if r.GetAllowed() {
		return "yes"
	}
	return "request"
}

// gatewayLabel is the first address of the pool of r, in the order of connectcli.Dial.
func gatewayLabel(r *werbotv1.AccessibleResource) string {
	return cmp.Or(r.GetSshAddress(), r.GetWsUrl(), r.GetRelayUrl())
}

func lsCommand(env Env) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "ls", Short: "List the resources you can open", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, p, err := loadProfile(env)
			if err != nil {
				return err
			}
			rs, err := listResources(cmd.Context(), p)
			if err != nil {
				return err
			}
			if asJSON {
				out := make([]lsJSON, 0, len(rs))
				for _, r := range rs {
					out = append(out, lsJSON{r.GetName(), r.GetType(), append([]string{}, r.GetKinds()...), gatewayLabel(r), accessLabel(r), r.GetRequestable()})
				}
				return writeJSON(env.Stdout, map[string]any{"resources": out})
			}
			if len(rs) == 0 {
				_, err = fmt.Fprintln(env.Stdout, "No accessible resources")
				return err
			}
			w := tabwriter.NewWriter(env.Stdout, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "NAME\tTYPE\tKINDS\tGATEWAY\tACCESS")
			for _, r := range rs {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.GetName(), r.GetType(), strings.Join(r.GetKinds(), ","), gatewayLabel(r), accessLabel(r))
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print one JSON document instead of a table")
	return cmd
}
