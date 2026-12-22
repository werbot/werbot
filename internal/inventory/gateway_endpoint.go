package inventory

import (
	"context"
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
	"github.com/werbot/werbot/internal/platform/wsurl"
)

// hostKeyLine opens the sealed private host key of pool r and returns its
// public half in authorized_keys format without the newline.
func (g *Gateways) hostKeyLine(ctx context.Context, r dbq.ListGatewaysRow) (string, error) {
	plain, err := g.keys.Open(ctx, r.OrgID, r.HostKeyCiphertext, r.HostKeyKeyID)
	if err != nil {
		return "", err
	}
	signer, err := gossh.ParsePrivateKey(plain)
	if err != nil {
		return "", err
	}
	return sshca.AuthorizedKey(signer.PublicKey()), nil
}

// PoolEndpoints returns every pool of the organization by id, without
// instances: clients need its SSHAddress and HostKey. Any member may read them.
// One host key that cannot be opened fails the whole list: a client that got it
// without that pool would drop the key it has pinned and then trust whatever
// answers at the address (Ruling T4c-a).
func (g *Gateways) PoolEndpoints(ctx context.Context, orgID uuid.UUID) (map[uuid.UUID]Gateway, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, err
	}
	var rows []dbq.ListGatewaysRow
	err = dbx.InOrg(ctx, g.pool, orgID, p.UserID, func(tx pgx.Tx) (err error) {
		rows, err = newStore(tx).ListGateways(ctx, orgID)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]Gateway, len(rows))
	for _, r := range rows {
		gw, err := g.toGateway(ctx, r)
		if err != nil {
			return nil, err
		}
		if gw.HostKey == "" {
			return nil, errHostKey
		}
		out[r.ID] = gw
	}
	return out, nil
}

// validAddress accepts "" (reset) or host:port with a port of 1 to 65535.
func validAddress(addr string) error {
	if addr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	n, perr := strconv.Atoi(port)
	if err != nil || host == "" || strings.ContainsFunc(host, func(r rune) bool { return r <= ' ' }) || perr != nil || n < 1 || n > 65535 {
		return invalid("ssh_address must be host:port with a port of 1 to 65535")
	}
	return nil
}

// validateWSURL accepts "" (reset) or a wsurl.Valid URL whose scheme is
// lower-case, as clients match it.
func validateWSURL(s string) error {
	if s != "" && (!wsurl.Valid(s) || !strings.HasPrefix(s, "ws://") && !strings.HasPrefix(s, "wss://")) {
		return invalid("ws_url must be a ws:// or wss:// URL with a host, without userinfo, query or fragment")
	}
	return nil
}

// RelayURL is the WebSocket URL of the SSH relay of a pool on the server at
// webURL (https becomes wss, http ws; the scheme's case does not matter and a
// path of webURL stays in front of /v1/ssh/; userinfo, query and fragment
// are dropped); "" when webURL is not an http(s) URL with a host.
func RelayURL(webURL string, poolID uuid.UUID) string {
	u, err := url.Parse(webURL)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := map[string]string{"https": "wss", "http": "ws"}[u.Scheme]
	if scheme == "" {
		return ""
	}
	return (&url.URL{Scheme: scheme, Host: u.Host, Path: strings.TrimRight(u.Path, "/") + "/v1/ssh/" + poolID.String()}).String()
}

// relayURL is the relay URL clients dial for the pool, "" while its relay is off.
func (g *Gateways) relayURL(id uuid.UUID, relay bool) string {
	if !relay {
		return ""
	}
	return RelayURL(g.webURL, id)
}

// Update replaces both addresses clients dial for the pool; "" resets one.
// A nil relay keeps the switch; otherwise it is set and written to the audit event.
// Owners and admins only.
func (g *Gateways) Update(ctx context.Context, id uuid.UUID, sshAddress, wsURL string, relay *bool) (Gateway, error) {
	var row dbq.ListGatewaysRow
	err := g.admin(ctx, func(p principal.Principal, st *dbq.Queries, tx pgx.Tx) error {
		if err := errors.Join(validAddress(sshAddress), validateWSURL(wsURL)); err != nil {
			return err
		}
		n, err := st.UpdateGateway(ctx, dbq.UpdateGatewayParams{ID: id, OrgID: p.OrgID, SshAddress: sshAddress, WsUrl: wsURL, Relay: relay})
		if err != nil {
			return err
		}
		if n == 0 {
			return errGatewayNotFound
		}
		data := map[string]any{"ssh_address": sshAddress, "ws_url": wsURL}
		if relay != nil {
			data["relay"] = *relay
		}
		if err := userActor(ctx, p).audit(ctx, tx, p.OrgID, "gateway.update", "gateway", id, data); err != nil {
			return err
		}
		rows, err := st.ListGateways(ctx, p.OrgID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rows, func(r dbq.ListGatewaysRow) bool { return r.ID == id })
		if i < 0 {
			return errGatewayNotFound
		}
		row = rows[i]
		return nil
	})
	if err != nil {
		return Gateway{}, err
	}
	out, _ := g.toGateway(ctx, row) // the update is done: a key not read now only leaves HostKey empty
	return out, nil
}

// toGateway is the pool r without instances. Call it outside a transaction: it
// may wait for the data key. A host key that cannot be opened is logged, once an
// hour for each pool, and left empty: List still shows the pool to its admins. A
// database that did not give the key says nothing about it: that is an error.
func (g *Gateways) toGateway(ctx context.Context, r dbq.ListGatewaysRow) (Gateway, error) {
	out := Gateway{ID: r.ID, OrgID: r.OrgID, Name: r.Name, CreatedAt: r.CreatedAt, SSHAddress: r.SshAddress, WSURL: r.WsUrl,
		Relay: r.Relay, RelayURL: g.relayURL(r.ID, r.Relay)}
	var err error
	if out.HostKey, err = g.hostKeyLine(ctx, r); orgkey.Unavailable(err) {
		return out, hostKeyUnread(ctx, r.OrgID, r.ID.String(), err)
	}
	if err != nil {
		g.logBroken(ctx, r.OrgID, r.ID, err)
	}
	return out, nil
}
