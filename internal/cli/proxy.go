package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

func newProxyCommand(env Env) *cobra.Command {
	var server, org string
	cmd := &cobra.Command{
		Use:   "proxy <resource | host[:port] | ws[s]://host[:port][/path]>",
		Short: "Connect stdin and stdout to a gateway, as an OpenSSH ProxyCommand",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolve := resolveProxyTarget
			if server != "" || org != "" {
				resolve = resolveResource
			}
			var home string
			var p *clientauth.Profile
			var rs []*werbotv1.AccessibleResource
			ep, err := resolve(cmd.Context(), args[0], func(ctx context.Context) ([]*werbotv1.AccessibleResource, error) {
				var err error
				if home, p, err = proxyProfile(env, server, org); err != nil {
					return nil, err
				}
				rs, err = listResources(ctx, p)
				return rs, err
			})
			if err != nil {
				return err
			}
			if org != "" { // the ssh of a printed config or of werbot ssh
				if err := refreshKnownHosts(env.Stderr, home, p, rs, args[0]); err != nil {
					return err
				}
			}
			if ep.RelayURL != "" { // from the list, so p is set
				ep.HTTPClient = relayClient(p)
			}
			return connectcli.Proxy(cmd.Context(), ep, env.Stdin, env.Stdout)
		},
	}
	cmd.Flags().StringVar(&server, "server", "", "server of the resource (default WERBOT_SERVER, else the last login); the argument is then always a resource")
	cmd.Flags().StringVar(&org, "org", "", "id of the organization the login must be in, as printed configs have it: also keeps their known_hosts current; the argument is then always a resource")
	return cmd
}

// proxyProfile is serverProfile, refused when it is signed in to another
// organization than org ("": any): the resource of the same name there is
// another machine.
func proxyProfile(env Env, server, org string) (string, *clientauth.Profile, error) {
	home, p, err := serverProfile(env, server)
	if err != nil || org == "" || strings.EqualFold(org, p.OrgID.String()) {
		return home, p, err
	}
	return "", nil, fmt.Errorf("this connection belongs to organization %s of %s, and werbot is signed in to organization %s; run werbot login --server %s --org %s, or replace the ssh config with what werbot ssh-config prints now",
		org, p.Server, p.OrgID, p.Server, org)
}

// serverProfile is the profile of server, or with "" the one every command uses.
func serverProfile(env Env, server string) (string, *clientauth.Profile, error) {
	if server == "" {
		return loadProfile(env)
	}
	getenv := env.Getenv
	env.Getenv = func(k string) string {
		if k == "WERBOT_SERVER" {
			return server
		}
		return getenv(k)
	}
	home, p, err := loadProfile(env)
	if errors.Is(err, clientauth.ErrNotLoggedIn) {
		return "", nil, fmt.Errorf("not logged in to %s; run werbot login --server %s", server, server)
	}
	return home, p, err
}

// resolveProxyTarget is the gateway of arg: a ws:// or wss:// URL, in any
// scheme case, as it is (list, which needs the profile, is not called), the
// pool of the accessible resource called arg, else arg as host[:port] (port
// 2222 by default).
func resolveProxyTarget(ctx context.Context, arg string, list func(context.Context) ([]*werbotv1.AccessibleResource, error)) (connectcli.Endpoint, error) {
	if u, err := url.Parse(arg); err == nil && (u.Scheme == "ws" || u.Scheme == "wss") {
		return connectcli.Endpoint{WSURL: arg}, nil
	}
	rs, err := list(ctx)
	if err != nil {
		return connectcli.Endpoint{}, err
	}
	if r, err := find(rs, arg); err == nil {
		return endpoint(r), nil
	}
	return connectcli.Endpoint{SSHAddress: connectcli.HostKeyAddr(connectcli.Endpoint{SSHAddress: arg})}, nil
}

// resolveResource is the pool of the accessible resource called name, and
// nothing else: werbot proxy --server and --org name a resource.
func resolveResource(ctx context.Context, name string, list func(context.Context) ([]*werbotv1.AccessibleResource, error)) (connectcli.Endpoint, error) {
	rs, err := list(ctx)
	if err != nil {
		return connectcli.Endpoint{}, err
	}
	r, err := find(rs, name)
	if err != nil {
		return connectcli.Endpoint{}, err
	}
	return endpoint(r), nil
}

// endpoint is the gateway pool of r, without the client of its relay: a new
// client is unequal to every other, and endpoints are compared.
func endpoint(r *werbotv1.AccessibleResource) connectcli.Endpoint {
	return connectcli.Endpoint{SSHAddress: r.GetSshAddress(), WSURL: r.GetWsUrl(), RelayURL: r.GetRelayUrl()}
}

// relayClient signs in to the relays of the server of p.
func relayClient(p *clientauth.Profile) *http.Client {
	hc := p.HTTPClient()
	hc.Transport = signInTransport{hc.Transport}
	return connectcli.RelayClient(p.Server, hc)
}

// signInTransport marks the final errors of the profile's token (signInError).
type signInTransport struct{ next http.RoundTripper }

func (t signInTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := t.next.RoundTrip(r)
	return res, signInError(err)
}

// proxyCommand is the OpenSSH ProxyCommand "<exe> proxy <arg>": both words
// quoted for the shell of goos and every % doubled, as ssh expands %-tokens.
func proxyCommand(exe, arg, goos string) string {
	return strings.ReplaceAll(quoteFor(exe, goos)+" proxy "+quoteFor(arg, goos), "%", "%%")
}

// resourceProxy is the OpenSSH ProxyCommand to resource in the organization and
// on the server of p, whatever the last login was to; words that need no quotes
// get none.
func resourceProxy(exe string, p *clientauth.Profile, resource, goos string) string {
	words := []string{exe, "proxy", "--server", p.Server, "--org", p.OrgID.String(), resource}
	for i, w := range words {
		if strings.ContainsFunc(w, func(r rune) bool { return !strings.ContainsRune(plainRunes, r) }) {
			words[i] = quoteFor(w, goos)
		}
	}
	return strings.ReplaceAll(strings.Join(words, " "), "%", "%%")
}

// plainRunes mean nothing to a shell. Brackets do: zsh refuses an IPv6 URL
// without quotes.
const plainRunes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:"

// quoteFor quotes s for the shell of goos. A Windows path never holds '"'; in a
// URL it is percent-encoded instead.
func quoteFor(s, goos string) string {
	if goos == "windows" {
		return `"` + strings.ReplaceAll(s, `"`, "%22") + `"`
	}
	return shellQuote(s)
}
