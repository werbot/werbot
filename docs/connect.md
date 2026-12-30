# werbot connect

`werbot connect` opens local ports that reach `tcp`, `udp` and other port resources through a gateway.

## Usage

```sh
werbot connect [flags] [<local_port>:]<resource>[:<target_port>] ...
werbot connect --gateway gw.example.com --login alice pg
psql -h 127.0.0.1 -p 5432
```

It opens a local port per resource on `127.0.0.1` and prints `<resource> → 127.0.0.1:<port> (tcp|udp)`; for an `mcp` resource also `MCP: http://127.0.0.1:<port>/mcp`, the URL for the MCP client ([mcp-proxy.md](mcp-proxy.md#people)). A resource with the `http` kind gets a port with a session token instead: see [Sites](#sites) and [Clusters](#clusters).

Variables and flags `WERBOT_CONNECT_GATEWAY` (`--gateway`, required, `host[:port]`, port defaults to `2222`, or a `ws://`/`wss://` URL: see [WebSocket](#websocket)) and `WERBOT_CONNECT_LOGIN` (`--login`, required): see [configuration.md](configuration.md#client-werbot-connect-werbot-login).

Other flags: `-i <key>` (otherwise the ssh-agent at `SSH_AUTH_SOCK` when it answers, otherwise `~/.ssh/id_ed25519`; an encrypted key file fails with `key <path> is encrypted; load it into ssh-agent`; the agent is never forwarded), `--known-hosts <path>` (default `~/.ssh/known_hosts`), `--once` (each TCP port closes after its first connection; the connection keeps working) and `--exec <command>` ([Sites](#sites), [Clusters](#clusters)).

- Each resource gets its own SSH connection as `<login>+<resource>`. The client asks `resource@werbot.com` for the resource and opens a UDP port when it has the `datagram` kind, otherwise a TCP port for `stream` (otherwise `Resource <resource> does not support port access`).
- Target port: `:<target_port>`, or the only port of the resource. A resource without ports, with several ports or with a range needs `:<target_port>` (`resource web has several ports (8000-8002); use web:<port>`).
- Local port: `<local_port>`, or the target port, plus 10000 below 1024 (`23` becomes `10023`, `53` becomes `10053`). A busy port fails with `local port <n> is busy; use <free>:<resource>`.
- The port listens on `127.0.0.1` only. On Linux a TCP connection from a process of another user is closed (the peer uid of the client socket, from `/proc/net/tcp` and `tcp6`); elsewhere, as with `ssh -L`, every local user of the machine can connect to it. A refused connection opens no gateway session and prints `<resource>: local connection refused: <reason>` (`peer uid <n>`, ...). UDP ports have no connections and get no peer check.
- Each TCP connection opens its own `direct-tcpip` channel (one gateway session, one access check) and passes half-closes on. When the local program closes its connection completely while the target still sends, input on its way has about 5 seconds to reach the target, then the session ends. On Windows such a close also loses the input that the client has not taken from the program yet, which happens when the target or the way to the gateway is slower than the program. A half-close has no such limit. While the target sends nothing, such a session ends at its idle timeout (`WERBOT_GATEWAY_IDLE_TIMEOUT`, default `5m`). When the target of a `tcp`, `telnet`, `postgres` or `redis` resource has closed its connection, the program gets the rest of the answer in its own time; one that does not read it holds the session until the same timeout, or until its maximum duration while it still sends. When both sides of a stream through an `ssh` resource have finished, the session waits up to 60 seconds for the target to take the last input ([connectors.md](connectors.md#when-the-local-program-leaves-a-forward)); keep `werbot connect` running for that time.
- When the target has closed its connection and the local program still sends while it reads slowly, the end of the answer can get lost at the local port. TCP does this with any server that closes first; it applies to `werbot connect`, `ssh -L` and the local port of `werbot agent run`. A program that reads the whole answer before it sends more gets all of it. So does one that ends its own direction after its last request; do that only with `tcp`, `redis` and `ssh` resources, a `telnet` or `postgres` session ends with it.
- A UDP port uses one `datagram@werbot.com` channel where each client address is a flow (at most 32; a new address beyond them is dropped until a flow has had no traffic for 2 minutes). The client frees a flow after 2 minutes whatever the resource's `flow_idle`: with `flow_idle` above 2 minutes and many client addresses, the gateway still holds the old flows, so its 32-flow cap can drop new flows until they age out.
- After a refused or failed channel open, datagrams are dropped for a backoff of 1 s doubling up to 30 s, and the same text is printed once.
- Gateway texts (`Access denied`, `Gateway is busy, try again later`, ...) are printed as they are. A refused resource exits with code 1; Ctrl+C closes everything with code 0.

Examples:

```sh
werbot connect pg                       # TCP: psql -h 127.0.0.1 -p 5432
werbot connect router                   # Telnet resource (port 23): telnet 127.0.0.1 10023
werbot connect dns                      # UDP (port 53): dig @127.0.0.1 -p 10053 example.com
```

<a id="sites"></a>

## Sites

A `site` resource (the `http` kind, see [apps.md](apps.md) for the browser) gets a local port that takes HTTP only from the clients that hold its session token, so that other processes and web pages in a browser cannot use it:

```sh
werbot connect grafana
grafana → http://127.0.0.1:10443 (http)
curl -H "X-Werbot-Session: wls_…" http://127.0.0.1:10443/
```

- The token is `wls_` and 32 random bytes in base64url (47 characters), new for every run. The first request of each connection carries it in `X-Werbot-Session: <token>` or `Authorization: Bearer <token>` (for CLIs that send only a bearer token). Its `Host` must be the port on `127.0.0.1`, `localhost` or `[::1]`, and its `Origin`, when present, the same `http://` origin. The token is compared in constant time.
- Any other connection, HTTP/2 with prior knowledge included, gets `HTTP/1.1 403 Forbidden` with `werbot: invalid local session token` and is closed before it reaches the gateway. The request header is read up to 64 KiB, within 10 s, and passed on unchanged (a connection that sends nothing is closed after 10 s or when `werbot connect` ends); later requests on the connection are not checked again. The gateway strips both token headers before the site.
- `--exec <command>` runs the command (split on spaces, no shell quoting) with `WERBOT_SITE_URL` (`http://127.0.0.1:<port>`) and `WERBOT_SITE_TOKEN` in its environment, needs exactly one `http` resource (`--exec needs exactly one http resource`), does not print the token, and exits with the command's exit code; the port closes with it. For shell syntax, put the commands in a script.

```sh
werbot connect --exec ./export-dashboards.sh grafana   # the script reads WERBOT_SITE_URL and WERBOT_SITE_TOKEN
```

### Cloud CLIs

The [presets](apps-presets.md#digitalocean-and-hetzner) `digitalocean` and `hetzner` keep the cloud token on the gateway. The vendor's CLI talks to the local port and sends the session token of the port in place of the cloud token, so your computer never holds the cloud token.

`doctl`, in a file `do.sh`:

```sh
#!/bin/sh
doctl --api-url "$WERBOT_SITE_URL" --access-token "$WERBOT_SITE_TOKEN" compute droplet list
```

`hcloud`, in a file `hcloud.sh`:

```sh
#!/bin/sh
HCLOUD_ENDPOINT="$WERBOT_SITE_URL/v1" HCLOUD_TOKEN="$WERBOT_SITE_TOKEN" hcloud server list
```

Make the script executable and run it, with the flags before the resource:

```sh
chmod +x do.sh
werbot connect --exec ./do.sh <resource>
```

`--exec` starts the file without a shell, so it needs the `#!` line and the execute permission. A request that needs an approval waits; if the CLI gives up first, run it again after the decision: the approval holds for 10 minutes. Whether a version of `hcloud` refuses a token of another length than Hetzner's own is not verified by Werbot.

<a id="clusters"></a>

## Clusters

A `kubernetes` resource ([kubernetes.md](kubernetes.md)) gets a local port that speaks HTTPS, with a certificate made for the run, and a kubeconfig of its own. The certificate is valid for 30 days: restart a run that is older than that.

```sh
werbot connect prod
prod → 127.0.0.1:10443 (kubernetes)
kubectl --kubeconfig "/tmp/werbot-kube-…/config"
```

- The kubeconfig holds the certificate of the port and a token of this run. It is a file of mode `0600` in a new directory of your temporary directory, removed when `werbot connect` ends. After `kill -9`, `SIGQUIT` or a crash it stays, but its port and token are gone with the process.
- The port asks every request for the token. Without it, or with a foreign `Host` or `Origin`, it answers `403` and nothing reaches the gateway. The token stops at the port: the gateway knows you by your SSH connection.
- `--exec <command>` runs the command with `KUBECONFIG` set to that file, needs exactly this one resource, and exits with the command's exit code.
- `kubectl exec`, `attach`, `cp` and `port-forward` work through the port. Each `exec` or `attach` is a session of its own, so it takes one slot of the gateway beside the slot of the connection ([commands](kubernetes-sessions.md#commands)).
- The gateway opens a stream to a cluster only from such a port. It refuses `ssh -L`, and [`--vnet`](vnet.md#security) gives a cluster no address. This keeps other users of the computer out by default. It does not stop a person from passing their access on.

```sh
werbot connect --exec k9s prod
```

## With werbot login

After [`werbot login`](cli.md) the login, the gateway, the key and `known_hosts` come from the profile, so `werbot connect pg` is enough. The gateway is the address of the resources' pool; resources in different pools need `--gateway`. The key is the profile certificate (renewed on each reconnect); `-i` and `--known-hosts` override the profile. Without a profile `werbot connect` works as described above.

<a id="websocket"></a>

## WebSocket

When the SSH port of the gateway is blocked (a corporate network, a balancer that passes only HTTPS), the client reaches the gateway's [WebSocket input](gateway.md#websocket-input) instead. SSH runs inside the WebSocket unchanged, with the same login, MFA, host key check and policy.

```sh
werbot connect --gateway wss://gw.example.com/v1/ssh --login alice pg
```

- `--gateway wss://host[:port][/path]` (or `ws://`) uses only the WebSocket; the path defaults to `/v1/ssh` only when the URL has none (`wss://gw.example.com/` keeps `/`), the port to `443` (`wss`) or `80` (`ws`).
- With `werbot login` the client takes the pool's `ssh_address`, `ws_url` and `relay_url` from the profile and tries them in this order, 3 s each ([Relay](#relay)). A pool with only a `ws_url` goes straight to the WebSocket. When all fail: `gateway unreachable: ssh <addr>: <err>; websocket <url>: <err>` and the error of the relay. The choice is made again on every reconnect.
- `HTTPS_PROXY` (and `HTTP_PROXY`, `NO_PROXY`) apply to the WebSocket: `wss://` goes through the proxy's `CONNECT`. A `ws://` URL through a plain HTTP proxy fails; use `wss://`.
- The gateway host key is checked inside SSH as described in [Host keys](#host-keys): under the SSH address when the pool has one, else under the URL's `host:port` (`[gw.example.com]:443` in `known_hosts`). A balancer that terminates TLS cannot stand in for the gateway.
- OpenSSH and `werbot ssh` reach a pool without an SSH address through [`werbot proxy`](cli.md#openssh-config).

## Relay

When the pool's [relay](gateway.md#relay) is on, the client can reach it through the server. The pool needs no SSH address and no open port. The relay at `relay_url` is the last way of the order above, so a pool with a reachable address keeps using it.

- The client signs in to the relay with the token of `werbot login`. SSH runs inside unchanged: the gateway checks the certificate, the second factor and the policy, and the host key is checked as in [Host keys](#host-keys). It has the name `werbot-relay-<pool id>` only when the pool has neither an SSH address nor a WebSocket URL; otherwise it keeps the name of that address.
- The client follows no redirect of the relay. It uses a `ws://` relay URL only when the profile server is `http://` too, so the token never leaves an `https://` server in clear text.
- A refusal prints one line: `the server did not accept the login, it expired or was revoked; run werbot login (401)`, `the server requires a second factor; add one in the web UI and try again (403)`, `no access to this gateway through the server, its relay is off, or no gateway that supports the relay is online (404)`, `too many connections; try again in <n> seconds (429)` (`too many relayed connections; try again later (429)` without a `Retry-After`), `plan limit reached: relay connections of the organization` (the [plan limit](usage.md#relayed-connections)), `the server cannot open the relay now; try again later (503)`, or `the server refused this login (403)` for any other refusal, for example an ended, paused or frozen run under `werbot mcp` (`werbot agent run` names the reason: [agents.md](agents.md)).
- A relayed connection must log in within 10 s (30 s on the SSH port). When it ends sooner than 30 s after it opened, the client prints `the gateway closed the relayed connection; if you were logging in, the login must finish within 10 seconds`. The time of a second-factor prompt has its own limit. Limits: [gateway.md](gateway.md#relay).

## Virtual network

`sudo werbot connect --vnet` gives every resource an address and a name `<resource>.<org>.werbot` instead of local ports, for TCP and UDP, on Linux and macOS: see [vnet.md](vnet.md).

## Without the client

TCP and Telnet need no client: `ssh -L <port>:<resource>:<port> <login>+<resource>@<gateway> -p 2222`, then connect to `127.0.0.1:<port>` (for Telnet, `telnet 127.0.0.1 2323` after `-L 2323:<resource>:23`). Every resource with the `stream` kind opens this way: databases, `mcp` and `site` too; an `ssh` resource needs `port_forwarding`. The port asks for no token, so every OS user of the computer can use it. A `kubernetes` resource does not open this way ([Clusters](#clusters)). UDP works only through `werbot connect`.

## Host keys

The gateway host key is checked like OpenSSH `StrictHostKeyChecking=accept-new`: an unknown key is appended to `known_hosts` (created `0700`/`0600`); a different key fails with `host key mismatch for <host:port>`. All instances of a pool share one host key.

## Reconnects

A `keepalive@openssh.com` goes every 30 s; three unanswered in a row count as a drop. After a drop the client dials again with a backoff of 1 s doubling up to 30 s while the local ports stay open, and prints each new dial error (`<resource>: reconnect failed: <error>; retrying`), so the balancer can route it to another instance.

- Running TCP connections end; a new one waits up to 10 s for the connection and is closed otherwise.
- UDP opens a new channel (a new session with an empty flow table) on the next datagram.
- A changed host key or a refused key ends the client with an error.

## Windows

Releases ship `werbot` for Windows as a `.zip` archive. On Windows the client commands (`login`, `ls`, `ssh`, `ssh-config`, `connect`, `proxy`, `status`, `logout`) are supported; `connect --vnet` and the server, gateway and web roles are not.
