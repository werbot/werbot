package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
)

func loginCommand(env Env) *cobra.Command {
	var server, org string
	var device bool
	cmd := &cobra.Command{
		Use: "login [--server URL] [--device] [--org <name|id>]", Short: "Log in to a Werbot server", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := clientauth.Home(env.Getenv)
			if err != nil {
				return err
			}
			if server == "" {
				server = env.Getenv("WERBOT_SERVER")
			}
			if server == "" {
				last := ""
				if cur, err := clientauth.Current(home, env.Getenv); err == nil {
					last = cur.Server
				}
				server = last
				if env.Interactive {
					prompt := "Server URL: "
					if last != "" {
						prompt = "Server URL [" + last + "]: "
					}
					answer, err := readLine(cmd.Context(), env, prompt)
					switch {
					case errors.Is(err, io.EOF):
						server = "" // Ctrl-D cancels instead of logging in to the last server
					case err != nil:
						return err
					default:
						server = cmp.Or(answer, last)
					}
				}
			}
			if server == "" {
				return errors.New("--server is required")
			}
			opts := clientauth.LoginOptions{Out: env.Stdout, OpenBrowser: env.OpenBrowser, Device: device, Org: org}
			p, err := clientauth.Login(cmd.Context(), home, server, opts)
			if err != nil {
				return err
			}
			signer, err := p.Signer(cmd.Context(), home)
			if err != nil {
				return err
			}
			cert, _ := signer.PublicKey().(*ssh.Certificate)
			_, err = fmt.Fprintf(env.Stdout, "Logged in to %s as %s; certificate valid until %s\n",
				p.Server, p.Login, certExpiry(cert).Format(time.RFC3339))
			return err
		},
	}
	cmd.Flags().StringVar(&server, "server", "", "Werbot server URL (default WERBOT_SERVER, else the last login)")
	cmd.Flags().BoolVar(&device, "device", false, "log in with a code entered in a browser on another device")
	cmd.Flags().StringVar(&org, "org", "", "organization to log in to, by name or id (it must be one of yours)")
	return cmd
}

func logoutCommand(env Env) *cobra.Command {
	return &cobra.Command{
		Use: "logout", Short: "Revoke the session and remove the profile", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, p, err := loadAnyProfile(env)
			if err != nil {
				return err
			}
			if err := p.Logout(cmd.Context(), home); err != nil {
				return err
			}
			_, err = fmt.Fprintf(env.Stdout, "Logged out of %s\n", p.Server)
			return err
		},
	}
}

// statusJSON is one profile of `werbot status --json`.
type statusJSON struct {
	Server             string `json:"server"`
	Login              string `json:"login"`
	Organization       string `json:"organization,omitempty"`
	TokenExpires       string `json:"token_expires"`
	CertificateExpires string `json:"certificate_expires,omitempty"`
	State              string `json:"state"`
	Agent              string `json:"agent,omitempty"`
	Error              string `json:"error,omitempty"`
}

func newStatusJSON(home string, p *clientauth.Profile) statusJSON {
	s := statusJSON{Server: p.Server, Login: p.Login, TokenExpires: p.TokenExpiry().UTC().Format(time.RFC3339), State: "ok", Agent: p.Agent}
	if until, ok := certExpiryAt(certPath(home, p)); ok {
		s.CertificateExpires = until.Format(time.RFC3339)
	}
	return s
}

func certPath(home string, p *clientauth.Profile) string {
	return filepath.Join(clientauth.Dir(home, p.Server), "id_ed25519-cert.pub")
}

func statusCommand(env Env) *cobra.Command {
	var asJSON, all bool
	cmd := &cobra.Command{
		Use: "status", Short: "Show the logged-in server, user, organization and certificate", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if all {
				return statusAll(cmd.Context(), env, asJSON)
			}
			home, p, err := loadAnyProfile(env)
			if err != nil {
				return err
			}
			if p.Agent != "" { // its token only exchanges for the agent: no API call
				if asJSON {
					return writeJSON(env.Stdout, newStatusJSON(home, p))
				}
				_, err = fmt.Fprintf(env.Stdout, "Server: %s\nUser: %s\nProfile: agent %s\n", p.Server, p.Login, p.Agent)
				return err
			}
			sess, err := werbotv1connect.NewAuthServiceClient(p.HTTPClient(), p.Server).
				GetSession(cmd.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
			if err != nil {
				return err
			}
			_, renewErr := p.Signer(cmd.Context(), home) // renews a certificate close to expiry
			if asJSON {
				s := newStatusJSON(home, p)
				s.Login, s.Organization = sess.Msg.GetUser().GetLogin(), sess.Msg.GetOrganization().GetName()
				return errors.Join(writeJSON(env.Stdout, s), renewErr)
			}
			_, err = fmt.Fprintf(env.Stdout, "Server: %s\nUser: %s\nOrganization: %s\nToken expires: %s\nCertificate: %s\n",
				p.Server, sess.Msg.GetUser().GetLogin(), sess.Msg.GetOrganization().GetName(),
				p.TokenExpiry().Format(time.RFC3339), certStatus(certPath(home, p)))
			return errors.Join(renewErr, err)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print one JSON document")
	cmd.Flags().BoolVar(&all, "all", false, "show every saved profile, not only the current one")
	return cmd
}

// statusAllTimeout bounds the session check of one profile in status --all.
var statusAllTimeout = 15 * time.Second

func getSessionWithin(ctx context.Context, p *clientauth.Profile) (*connect.Response[werbotv1.GetSessionResponse], error) {
	ctx, cancel := context.WithTimeout(ctx, statusAllTimeout)
	defer cancel()
	return werbotv1connect.NewAuthServiceClient(p.HTTPClient(), p.Server).
		GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
}

// statusAll checks every saved profile online. One failing profile never fails the command,
// and no certificate is renewed.
func statusAll(ctx context.Context, env Env, asJSON bool) error {
	home, err := clientauth.Home(env.Getenv)
	if err != nil {
		return err
	}
	ps, err := clientauth.Profiles(home)
	if err != nil {
		return err
	}
	out := make([]statusJSON, 0, len(ps))
	for _, p := range ps {
		sess, err := getSessionWithin(ctx, p)
		s := newStatusJSON(home, p) // after the call: a refresh during it changes the expiry
		switch {
		case errors.Is(loginRequired(err), clientauth.ErrLoginRequired):
			s.State = "expired"
		case err != nil:
			s.State, s.Error = "error", err.Error()
		default:
			s.Organization = sess.Msg.GetOrganization().GetName()
		}
		out = append(out, s)
	}
	if asJSON {
		return writeJSON(env.Stdout, map[string]any{"profiles": out})
	}
	w := tabwriter.NewWriter(env.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SERVER\tLOGIN\tTOKEN EXPIRES\tCERTIFICATE\tSTATE")
	for _, s := range out {
		state := s.State
		if s.Error != "" {
			state += ": " + s.Error
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.Server, s.Login, s.TokenExpires, cmp.Or(s.CertificateExpires, "none"), state)
	}
	return w.Flush()
}

// certExpiry is the end of the certificate validity.
func certExpiry(c *ssh.Certificate) time.Time {
	if c == nil {
		return time.Time{}
	}
	return time.Unix(int64(c.ValidBefore), 0).UTC() //nolint:gosec // certificate times fit in int64
}

// certExpiryAt is the end of the validity of the certificate file at path.
func certExpiryAt(path string) (time.Time, bool) {
	raw, err := os.ReadFile(path) //nolint:gosec // the user's own profile directory
	if err != nil {
		return time.Time{}, false
	}
	k, _, _, _, err := ssh.ParseAuthorizedKey(raw)
	cert, ok := k.(*ssh.Certificate)
	if err != nil || !ok {
		return time.Time{}, false
	}
	return certExpiry(cert), true
}

// certStatus describes the saved certificate: "valid until <time>", "expired <time>" or "none".
func certStatus(path string) string {
	until, ok := certExpiryAt(path)
	switch {
	case !ok:
		return "none"
	case time.Now().After(until):
		return "expired " + until.Format(time.RFC3339)
	}
	return "valid until " + until.Format(time.RFC3339)
}
