# Connectors

For developers who add a target type. A connector serves one resource type on the gateway; the server, UI and connect hints take the type from the registry.

## Pipeline

A front accepts the user in its own protocol and produces a session of one kind. A connector serves the kinds it declares. A new front or connector costs M+N, not M×N.

- Kinds: `terminal`, `exec`, `stream`, `datagram` and `http` (`operation` comes later).
- Front `ssh`: shell and exec with a PTY give `terminal`; exec without a PTY gives `exec`; `direct-tcpip` gives `stream`; the channel `datagram@werbot.com` (only `werbot connect`) gives `datagram`.
- Fronts `tunnel`, `mcp` and `web` are on the roadmap.
- The interfaces live in `internal/gateway` and move to `sdk` unchanged in wave 1.

## The Connector interface

```go
type Connector interface {
	Type() string
	Kinds() []Kind
	Serve(ctx context.Context, s *Session) error // ctx is canceled on terminate and drain
}
```

`Session` carries the fields of its kind: `Terminal`, `Exec`, `Stream` or `Datagram` (a `Datagrams` with `Recv`, `Send` and `Close`), plus `Target`, `PinKey`, `SignCert`, `CheckHostCert`, `Recording`, `Resource`, `Secret` and `Dial`. `Dial` connects to the target; on the embedded gateway it refuses local addresses. A connector that reaches its target through `Dial` (every built-in one) also implements `TargetDialer` (`DialsTarget()`), so the pipeline checks the host before it starts the session.

## What the pipeline does

- Enforces `WERBOT_GATEWAY_MAX_SESSIONS` and `WERBOT_GATEWAY_SPOOL_MAX`.
- Authenticates the user and checks the policy `<type>.connect`.
- Checks that the kind is in `Kinds()`.
- Fetches the credential through the server for one session. When the credential is a reference, the pipeline reads the value from the secret store first and refuses the session if it cannot ([Secret store references](#secret-store-references)); the connector gets the value in `Session.Secret` either way.
- Records the session.
- Recovers panics: the session ends with `internal_error`, neighbours live.
- Cancels `ctx` on terminate and drain.
- Delivers `EndSession` through the spool.
- Counts metrics and logs the error from `Serve` without the secret value.

## Secret store references

A reference is `<scheme>://<store>/...`: `vault://` for Vault and OpenBao ([vault.md](vault.md#credential-references)), or the scheme of another store kind the server offers (`SecretStoreService/ListSecretStoreKinds` lists each kind with its scheme, licence feature and login methods). The web UI offers the schemes of these kinds and refuses another one before saving.

- The scheme must match the kind of the named store: another scheme is refused on save (`reference scheme does not match store kind`) and, on the gateway, refuses the session with `credential reference not found` before any store request.
- A store kind the gateway binary does not have, or an Enterprise kind without a license grant, refuses the session with `credential store unavailable`; the gateway never calls the store. An expired license keeps existing references working.
- **Rotation.** When the target refuses the credential at login (`ssh`, `telnet`, `postgres` with SQLSTATE `28P01` or `28000`, `mysql` with ERR `1045`, `redis`, `mongodb`; `elasticsearch` on a `401` to the session's login, also later in the session), the gateway reads the reference once more and retries the login once, on a new connection (`elasticsearch`: the same request once more), only with a value different from the first one; a reference pinned to a version is not read again. A second refusal ends the session like a wrong stored value. A session gets at most one such reread; it is audited as a second `secret.fetch` with `refetch: true`, and output masking covers both values.
- **Text bound for the server.** Once the session has read the value (both values after a reread), the gateway replaces it with `[redacted]` in the session text it sends to the server: querylog lines (the text AI summaries read), the final command and paths of a console session, approval requests, and refused console lines with their paths. A value shorter than 4 bytes stays, as in output masking. Recordings (terminal input and output, exec output) are not redacted: they keep the original as the forensic record. The opening command and its approval are sent before the read and go as typed. An agent write whose text holds the session's own credential value is never released after approval (fail-closed): the approvers saw the redacted text, whose hash does not match the operation the gateway checks.

## Admin slot

Besides `primary` and `agent_readonly`, a resource has a third credential slot, `admin`: the account Enterprise modules manage the target with (dynamic database users, rotation). It holds a login name and a value or a [reference](#secret-store-references), of a kind the resource type accepts.

- Set it in the **Admin credential** block of the Credentials tab, shown when the license has `dynamic_db_users` or `rotation`, or with `SetCredential` (`slot: "admin"`, `username`). The login name is required: 1 to 128 letters, digits or `_.@$-`, starting with a letter, a digit or `_`. A `username` with another slot is refused with `username is only for the admin slot`. `ClearCredential` with `slot: "admin"` removes it.
- `GetResource` and `ListResources` show `admin_credential_kind`, `admin_username` and `admin_credential_ref`, never the value. Changes are audited like the other slots, with `slot` and `username` in the event data.
- The admin credential never reaches a session or a connector. Only modules get it, on the conditions in [gateway.md](gateway.md#enterprise-modules).
- A credential can carry a login name (`Secret.Username`). The admin slot always does; a credential a module issues for a session may too. The `postgres`, `mysql` and `mongodb` connectors log in to the database with that name when it is set, else with the user of the resource config.

## What a connector must do

- Work only through `Session`.
- Not log: return the error.
- Start nothing before the first `Serve` (0 goroutines, 0 listeners).
- Return from `Serve` when `ctx` is canceled.
- Reach the target only through `Session.Dial`, with the context of the session: the gateway closes these connections with the session.
- Write output and input to `Recording.Output` and `Recording.Input`.
- Verify the target host key through `PinKey` (TOFU through the server), or through `CheckHostCert` where the resource requires a host certificate.
- Take copy buffers from the shared `sync.Pool`.
- Log in to the target through `gateway.LoginWithRefetch` and wrap a refused login in `gateway.ErrTargetAuth`; any other error is not retried.

## Adding a connector

1. Add the resource type package `internal/connector/<type>`: `connector.Register` with its `Kinds` (server, UI and the connect hint read it), `Recorded` (a subset of `Kinds`) and, for `stream` or `datagram`, `Endpoint`.
2. Add the gateway package `internal/gateway/<type>connector` with the `Connector` and `gateway.RegisterConnector(c)` (a duplicate type or empty `Kinds` panics).
   Blank-import both packages in `internal/app/connectors.go`: without the import the server does not know the type and the gateway does not serve it.
3. Add the Cedar action `<type>.connect`.
4. Add a `_test.go` with `connectortest.Run(t, c, target)`, and a case for each kind in `endCases` (`internal/gateway/targetend_cases_test.go`): its connection to the target closes with the session. Without the case `TestEveryConnectorHasAnEndCase` fails.
5. Instances announce their connectors at enrollment and in every heartbeat: a resource of the new type is served only by a pool where every online instance has the connector.

## Contract test

`connectortest.Run` checks that:

- every declared `Kind` works with the test target;
- a canceled `ctx` ends `Serve` within 1 s;
- no goroutine is left;
- the secret value is not in the error from `Serve` or in the log;
- `Recording.Output` and `Recording.Input` are used for the recorded kinds only;
- no goroutine starts between registration and the first session;
- `Kinds()` equals the type on the server;
- a `TargetDialer` dials only through `Session.Dial`.

`connectortest.Echo` is an example (`stream`, reachable with `ssh -L`).

## Built-in connectors

| Type | Name in the web UI | Level | Kinds | Recorded | Notes |
| --- | --- | --- | --- | --- | --- |
| `ssh` | SSH | L2 | `terminal`, `exec`, `stream` | `terminal`, `exec` | `port_forwarding` is off by default; `stream` is `ssh -L`. `remote_forwarding` is off by default; with it, `ssh -R` is a `stream` (see below). Credentials `password`, `private_key` or `ssh_ca` ([SSH certificates](#ssh-certificates)). |
| `telnet` | Telnet | L2 | `terminal`, `stream` | `terminal`, `stream` | Auto-login and recording. The gateway to target leg is plain text: run the gateway next to the equipment. |
| `tcp` | TCP | L1 | `stream` | none | Several ports, RBAC per port; only bytes are counted. |
| `postgres` | PostgreSQL | L3 | `stream` | query log (`querylog`) | Direct PostgreSQL client connection through `werbot connect`; the gateway holds the credential and logs every operation. See [databases.md](databases.md). |
| `mysql` | MySQL | L3 | `stream` | query log (`querylog`) | Direct MySQL and MariaDB client connection through `werbot connect`; the gateway holds the credential and logs every operation. See [databases.md](databases.md#mysql-and-mariadb). |
| `redis` | Redis | L3 | `stream` | query log (`querylog`) | Direct Redis client connection (RESP2 and RESP3) through `werbot connect`; one server, no Cluster or Sentinel. See [redis.md](redis.md). |
| `mongodb` | MongoDB | L3 | `stream` | query log (`querylog`) | Direct MongoDB driver or `mongosh` connection through `werbot connect`; the gateway logs in and shows a standalone server. See [mongodb.md](mongodb.md). |
| `elasticsearch` | Elasticsearch | L3 | `stream` | query log (`querylog`) | HTTP requests to Elasticsearch through a local port of `werbot connect`; the gateway adds the credential. See [elasticsearch.md](elasticsearch.md). |
| `mcp` | MCP server | L3 | `stream` | query log (`querylog`) | An MCP server over Streamable HTTP through a local port of `werbot connect` or the agent's `<resource>__<tool>` tools; the gateway adds the credential, decides each tool call (`mcp.call`) and pins the tools. See [mcp-proxy.md](mcp-proxy.md). |
| `site` | Web application | L3 | `http`, `stream` | query log (`querylog`) | A web application behind the apps domain of its pool; the gateway decides each request (`site.query`) and has 21 built-in [presets](apps-presets.md): `upstream` is `https://`, `http://` or `h2c://`; `slug` is its subdomain (default the resource name, unique in the pool). Credentials `basic`, `api_key`, `headers`, `cookie` or `client_cert`. The `http` kind needs the gateway `https` front ([apps.md](apps.md)). |
| `udp` | UDP | L1 | `datagram` | none | Request-response protocols only: DNS, SNMP, syslog, NTP, RADIUS. RTP and VoIP do not fit: UDP rides over TCP. `flow_idle` (default `2m`), up to 32 flows per session, 8192 bytes per datagram. |
| `kubernetes` | Kubernetes | L2 | `http`, `stream` | query log (`querylog`) | The API of a Kubernetes cluster behind the apps domain of its pool; the gateway impersonates the user and journals each request. `exec` and `attach` are sessions of their own with a recording; `port-forward` passes and is journaled. Credential `kubeconfig` (mode `kubeconfig`). The health probe asks `/version` and a [resource check](kubernetes.md#resource-check) asks what the gateway may do. See [kubernetes.md](kubernetes.md). |
| `gcp_console` | Google Cloud | L1 | none | none | The Google Cloud console. No gateway session and no pool: the server signs the person in with SAML and the browser goes to the cloud. See [idp-consoles.md](idp-consoles.md). |
| `azure_portal` | Azure Portal | L1 | none | none | The Azure portal, the same way. See [idp-consoles.md](idp-consoles.md#set-up-azure). |

`Endpoint` sets the host and ports a `stream` or `datagram` session may reach (and the TCP health check); `Recorded` sets the kinds whose payload is recorded as asciicast; the commands of a cluster are recorded without being in it, each as a session of kind `exec` or `terminal`. The health check is a TCP connect from two instances of the pool; `udp` and types without kinds have none.

A type without `Kinds` has no gateway session: it declares no `Recorded` and no `Endpoint`, has no gateway package, and its resources never get a pool.

## Remote forwarding (`ssh -R`)

A resource of type `ssh` with `remote_forwarding` on accepts remote forwards on a direct login (`<login>+<resource>`). The gateway asks the target to listen on the bind address and opens a `forwarded-tcpip` channel to the client for every connection that arrives there.

- Policy: the request is decided as `ssh.connect` (with the MFA rules, so the second factor comes from the login) and then as `ssh.remote_forward`, both with the bind port as `context.port`. Bindings and JIT grants already cover `ssh.remote_forward`; narrow it with a custom Cedar `forbid` on the action. Agents never get it: their baseline permits only `exec`.
- Bind address: only `localhost`, `127.0.0.1`, `::1` or an empty host (the target's `localhost`). Any other host, `0.0.0.0` included, and port `0` are refused, as is a second forward of the same address on the connection. The client gets back the bind host it sent.
- Session: one `stream` session per forward, target `<bind_host>:<bind_port>` (an empty host is `localhost`), not recorded; only bytes are counted. Port-bound bindings limit the bind port.
- End: `cancel-tcpip-forward` or closing the connection ends the session as `closed`. When the gateway ends it (`access_revoked`, `terminated`, `idle_timeout`, `max_duration`, a target failure), it closes the whole SSH connection, its other channels included, so the client learns that the forward is gone.
- Connections: at most 448 at a time for all remote forwards of an SSH connection together. The gateway closes the next one at the target and logs a line at `WARN` ([scaling.md](scaling.md#resources)).
- Idle timeout: a forward without traffic idles out like any `stream`. Raise the resource `idle_timeout` (up to 24 h) for long-lived forwards.
- A connection that reaches the port in the first moment after it was opened can be refused; connect again.
- Run `ssh -R` as a separate `ssh` with `-N -o ExitOnForwardFailure=yes`: a refused forward then fails the command, and a gateway-ended forward does not take other sessions with it.

## When the local program leaves a forward

For `ssh -L`, `ssh -R` and `werbot connect` to an `ssh` resource:

- A half-close is passed on in both directions, and the other direction goes on.
- When both directions have ended, the session of `ssh -L` or `werbot connect` goes on until the SSH server of the target has passed on all input and closed the channel, at most 60 seconds. Then the session ends as `closed`. It keeps its place on the gateway until then.
- When the target has not taken all input after 60 seconds, or its SSH connection is lost before that, the session ends as `error`. The line `session: connector failed` in the log of the gateway has the session, the resource, the bytes sent and how many of them are left at most. The gateway does not see the exact number. Input that the machine of the target has received for a program counts as taken.
- The end of the access, any other end by the gateway and the end of the client's SSH connection end this wait at once. While a gateway stops, the wait has the time of every running session (`WERBOT_GATEWAY_DRAIN_TIMEOUT`).
- When the client closes the channel while the target still sends, input on its way has about 5 seconds to reach the target. Then the session of `ssh -L` or `werbot connect` ends. The session of `ssh -R` is the forward and goes on; the connection at the target can stay open until its input is taken or the forward ends.
- With `ssh -L` and `ssh -R`, the OpenSSH client passes the end of a program on only when its waiting input has been taken. Until then the session goes on.
- While the target sends nothing, such a session ends at its idle timeout.
- When the access ends, the gateway closes the connection to the target at once, also while input waits, and sends not one byte more ([Ending sessions](jit.md#ending-sessions)).

For a `tcp`, `telnet`, `postgres` or `redis` resource, when the target has closed its connection:

- The client gets the rest of the answer in its own time, also when it still sends. A program behind a local port can still lose the end of it there ([connect.md](connect.md#usage)).
- Input that the target no longer takes is dropped, and the session ends as `error` after the answer. A query or command in it does not run and has no line in the query log.
- A client that does not read the answer holds the session until its idle timeout. While it still sends, the session goes on until its maximum duration.
- When the access ends, the gateway closes the session at once, also while the answer waits.

## SSH certificates

The `ssh` type has two fields and one credential kind for certificates ([ssh-ca.md](ssh-ca.md)):

- `host_cert_required` (`ssh.Config` field 6): the target must present a host certificate of the organization's host CA whose principals include the resource host; a bare host key is refused with `SSH host key mismatch for <resource>`, and nothing is pinned.
- `agent_login` (field 7): the target login of AI agent sessions when the credential is `ssh_ca`; empty means `login`. It is checked like `login`.
- `ssh_ca` credential: stores no value. For each session the connector makes an ed25519 key pair, has the server sign the public key through `Session.SignCert` (a 5-minute certificate for the one login) and signs in with it; the private key stays in the gateway's memory.

Resources without `host_cert_required` use trust on first use and offer no certificate host key algorithms, so a target that also has a host certificate keeps presenting the plain key pinned before.

## Presets

A preset is a resource type without code: a name on top of the `tcp` or `udp` connector. Owners and admins manage presets in the web UI (Resources, Presets) or through `ResourcePresetService`; every member sees them in the resource type list next to the built-in types.

- Fields: `name` (`^[a-z][a-z0-9-]{0,31}$`, cannot be a built-in type name or, for a new preset, the name of a built-in [application preset](apps-presets.md)), `base_type` (`tcp` or `udp`), `display_name`, `icon` (a name from the web icon registry, empty for the base type icon), `default_ports` (1 to 16 ranges), `category` and `launch_hint`. `name` and `base_type` never change after creation.
- `launch_hint` is shown as text on the resource page. `{host}` becomes `127.0.0.1` and `{port}` the local port of `werbot connect`, for example `psql -h {host} -p {port}`.
- A resource made from a preset is stored with the base type and the `preset_id`. The connector, the config and the policy are those of the base type; the preset only supplies default ports, the category and the hint in the UI.
- A preset that resources still use cannot be deleted (`FailedPrecondition`); delete or move the resources first.

## Heavy and third-party connectors

A heavy connector (for example `guacd` for RDP) or a third-party one implements the same `Connector` through an adapter to an external process (go-plugin or a sidecar), passes the same `connectortest.Run` and runs only on specialised pools, so other pools do not pay for it. Werbot has no such adapter yet: it comes with the first heavy connector.
