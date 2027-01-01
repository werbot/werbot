# Security

## Reporting a vulnerability

Report privately through GitHub private vulnerability reporting (https://github.com/werbot/werbot/security/advisories/new) or by email to `security@werbot.com`. Do not open public issues for vulnerabilities. Which releases get fixes: [Supported versions](#supported-versions).

## Supported versions

Werbot follows semantic versioning from `v1.0.0` ([upgrading.md](upgrading.md#versioning-1x)). Security fixes go to the current minor release and the previous one: with `1.4.x` current, `1.4.x` and `1.3.x` get them. The `0.x` releases (the public beta) are not supported from `v1.0.0` on; upgrade them as in [upgrading.md](upgrading.md#upgrade-from-the-beta).

## Verifying releases

Every release is signed keyless with cosign through GitHub OIDC. The release workflow builds the web UI in a separate job without `id-token`, so no bun or npm code runs in the job that signs.

Download `checksums.txt`, `checksums.txt.sigstore.json` and the archive for your platform from the release page, then:

```sh
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/werbot/werbot/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --check --ignore-missing checksums.txt   # macOS: shasum -a 256 --check --ignore-missing checksums.txt
cosign verify \
  --certificate-identity-regexp '^https://github\.com/werbot/werbot/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/werbot/werbot:v1.3.1
```

Expected output: `Verified OK`, `<archive>: OK` and `The cosign claims were validated`. Use cosign 3.x: the image signature is stored in the new bundle format, and cosign 2.x prints `no signatures found` for it. To pin one release exactly, replace the regexp by `--certificate-identity https://github.com/werbot/werbot/.github/workflows/release.yml@refs/tags/v1.3.1`.

The Helm chart of the gateway ([gateway-install.md](gateway-install.md#helm)) is signed the same way, with the identity of the release workflow. Its tag is the version without `v`:

```sh
cosign verify \
  --certificate-identity-regexp '^https://github\.com/werbot/werbot/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/werbot/charts/werbot-gateway:1.3.1
```

`helm verify` does not apply: the chart has no provenance file, only the cosign signature.

## SBOM

Each archive has an SPDX SBOM in the release assets: `*.tar.gz.sbom.json` and `*.zip.sbom.json`. The image SBOM:

```sh
docker buildx imagetools inspect ghcr.io/werbot/werbot:v1.3.1 --format '{{ json .SBOM }}'
```

## Package signing

Each rpm and the metadata of both repositories at `https://pkg.werbot.com` are signed with one GnuPG key; a deb is checked by its hash in the signed index. Its primary key (RSA 4096) is kept offline. Two signing subkeys sign: CI holds only the first, so the second can take over without any action on your machines. `https://pkg.werbot.com/gpg.key` holds the primary key and both subkeys.

Fingerprints, as `gpg --show-keys --fingerprint --with-subkey-fingerprint gpg.key` prints them:

- Primary key (certifies, kept offline): `CDEF A542 2EF4 16BF 6039  5EDB 469C 2173 7E31 A0AB`
- First signing subkey (signs the releases): `A573 1D60 9E3E CCFC 6C47  AA8A AF25 BAF0 3F81 1C86`
- Second signing subkey (the reserve): `D4A8 ED48 43BA 5A41 5018  73EB C862 781E AA8A BF49`

Compare the fingerprints of `gpg.key` with these before you trust the key. `dnf` shows the fingerprint of a signing subkey when it imports a key, `gpg` shows all three with the command above. `apt-get` and `dnf` then refuse a package or an index that this key did not sign ([gateway-install.md](gateway-install.md#packages)). How the key is made, kept and rotated: [pkg-repo.md](maintainers/pkg-repo.md) and [pkg-repo-upkeep.md](maintainers/pkg-repo-upkeep.md). `install.sh` downloads no key: the server serves it with the public key of its own release inside, so the key and the script come from one place.

Running `curl | sh` trusts two parties: your Werbot server, which serves the script over TLS, and the package repository whose key the script carries. A compromised server could serve another script. Run the command only against a server you trust, read the script first (`curl -fsSL <server>/install.sh | less`), or install the packages by hand after you compared the fingerprint. The script refuses an `http://` server unless it is on loopback, and it never turns a signature check off. Where its token can be seen: [gateway-install.md](gateway-install.md#where-the-token-can-be-seen).

## Threat model

- User traffic goes straight to a gateway. Its SSH port is the only thing open on the resource network. With the [relay](#ssh-relay) on, users may also come through the server, and the gateway needs no inbound port.
- The server never connects to a gateway. Each gateway instance holds one outbound mTLS connection to the server.
- Credentials are issued per session and only for resources of that instance's pool. A gateway does not cache them: without the server, new sessions are refused.
- Recordings are protected by a hash chain and a manifest signed by the server.
- Secrets of an organization are encrypted with a key of its own, which is stored encrypted with `WERBOT_SECRET_KEY` ([organization-data.md](organization-data.md#keys)); secrets of accounts and of the installation are encrypted with `WERBOT_SECRET_KEY` itself (AES-256-GCM). Only the server holds the keys.
- A suspended organization, or one that waits for its deletion, can be read but not changed, and no session runs in it; the owners of a suspended one still decide about [support access](support-access.md) and can change its emergency access and **MSP access** ([failure-modes.md](failure-modes.md#an-organization-that-is-not-active)). A suspension does not stop the owner from reading and exporting the data. A blocked organization can be neither read nor exported, by nobody in it and not by support ([what stays open](failure-modes.md#a-blocked-organization)). The purge of a deleted organization destroys its data key, so sealed copies of its data cannot be read without a database backup from before ([organization-data.md](organization-data.md#delete-the-organization)).
- Do not publish `/metrics` (`WERBOT_METRICS_ADDR`, `WERBOT_GATEWAY_HTTP_ADDR`) to the outside.
- A compromised server is outside the threat model.
- A compromised gateway can flood the audit log with denials. Each instance reports at most 100 denials per 15s heartbeat, so it adds at most 100 `session.deny` and `session.command_denied` rows per 15s; the rest only count in `werbot_gateway_denials_dropped_total`.
- The gateway has no per-IP limit on pre-auth SSH connections. Limit connections per source IP on the load balancer or firewall in front of the gateway SSH port.
- The https front of web applications has no limit on requests with an unknown session cookie. Each one costs a call to the server and a database read, and gives no access. Limit requests per source IP on the load balancer or firewall in front of the gateway.

### Databases, MCP, targets and secrets

- **Agents on databases.** The read-only guarantee for an AI agent is only the rights of its `agent_readonly` credential. A gateway checks those rights when the credential is set and every 10 minutes, and only status `ok` lets agents in ([databases.md](databases.md#agent-credential)). The query classifier is a second layer: it decides what an agent may try, not what the database lets it do. A text the classifier cannot judge is `opaque`; the agent baseline denies it unless a command rule for agents allows it or asks for an approval.
- **Remote MCP: client documents (CIMD).** The server fetches an MCP client's metadata document from its `client_id` URL. It refuses a URL that is not `https`, a private, loopback or link-local address (checked on the address dialed), redirects, answers over 16 KiB and fetches over 5 s, so a client URL cannot make the server reach private, loopback or link-local addresses ([mcp-remote.md](mcp-remote.md#client-metadata-fetch)).
- **Remote MCP: token audience.** An MCP access token is valid only for the resource `<WERBOT_PUBLIC_URL>/mcp`. A token for the API or for another resource is refused at `/mcp`, and an MCP token never works on the API ([mcp-remote.md](mcp-remote.md#standards)).
- **Plans.** An approved `propose_plan` covers only its `approval` steps, as written. A plan never lifts a `deny` ([mcp-remote.md](mcp-remote.md#propose_plan)).
- **MCP proxy: changed tools.** The gateway pins each upstream tool by the SHA-256 of its description and input schema. A new tool is trusted on first use (pinned `approved`); a tool whose hash changes is blocked and hidden until an owner or admin approves the new version, and a tool without an approved pin is never called ([mcp-proxy.md](mcp-proxy.md#tool-pins)).
- **MCP proxy: client tokens.** The client's own headers, its token included, never reach the upstream. The gateway forwards a fixed list of protocol headers and adds the credential of the session ([mcp-proxy.md](mcp-proxy.md#credentials)).
- **Target CA.** The CA that signs the gateway's logins to SSH targets is separate from the user CA: a certificate a person gets for the gateway never logs in to a target. A target certificate is for one session key, has exactly one principal (the login) and is valid for 5 minutes after signing. The CA private keys never leave the server, or, with Enterprise key stores, the KMS or HSM that holds them; only the server signs, and gateways never reach a key store ([ssh-ca.md](ssh-ca.md#ca-keys-in-a-key-store)).
- **Key stores.** An Enterprise key store client uses no proxy, reads no `AWS_*`, `GOOGLE_*` or `AZURE_*` variable, `~/.aws` or instance metadata, and talks only to the provider's own hosts; its static credentials are sealed with the [key of the organization](organization-data.md#keys) and never appear in answers, logs, audit data or errors. A server that reaches the internet only through a proxy cannot use a cloud key store. A store failure refuses the signature (`key store unavailable`); no built-in key signs instead.
- **Audit export.** Delivery is at least once: a retry can send an event again, so a receiver deduplicates by the event id. The export never drops an event; only retention (which writes `export.gap`) or an audited Reset skips events. Syslog has no delivery acknowledgement: a batch counts as delivered once it is written and the receiver closes the connection without an error ([audit-export.md](audit-export.md#delivery-guarantees)).
- **Kubernetes clusters.** The gateway's account may only impersonate ([RBAC](kubernetes.md#rbac)); on 1.36 and later the chart uses constrained impersonation. A redirect from a cluster reaches the client unchanged and without a credential, and a live token of another cluster gets `403`. A hostile cluster cannot make the gateway hold more `exec` data than the [bounds](scaling.md#resources) allow, and a gateway runs a bounded number of commands. An `exec` or `attach` that the gateway cuts, or whose connection drops, is an error for the client over WebSocket and SPDY.
- **Web applications: header sign-in.** An application that trusts an identity header believes everyone who can reach it. The gateway removes the client's copies of these headers, but only the network keeps others from the application itself: let it accept connections from the gateways only. The header is the login of the Werbot user, which the person chooses with the invitation or which comes from their email, so they can get the local account of the application with the same name. New users cannot get the logins `admin`, `administrator` and `root`; other names are not reserved, and users who already had one of the three keep it ([apps-presets.md](apps-presets.md#header-sign-in)). The badge **Header SSO unverified** marks resources where the application cannot check the sender ([apps-presets.md](apps-presets.md#header-sign-in)). Prefer a preset with a signed token.
- **Web applications: sign-in with Werbot.** An application can use Werbot as its OpenID Connect provider ([idp.md](idp.md)). Codes go only to registered addresses on the application's own host, only for a person who may open it, and only to the browser that approved the sign-in. The client secret is sealed with `WERBOT_SECRET_KEY` and shown once. The tokens live five minutes, and the API and MCP refuse them. Three things are left to the application. It must recognize people by `sub`: members change their `email` and `name` themselves, and Werbot does not check a new email ([idp.md](idp.md#which-account-a-person-gets)). It must tie `state` to the browser, because a sign-in finishes without a click. It ends its own session, because Werbot cannot ([idp.md](idp.md#what-a-sign-in-does-not-do)).
- **Cloud consoles: sign-in with Werbot.** Werbot is the SAML identity provider of the Google Cloud console and the Azure portal ([idp-consoles.md](idp-consoles.md)). It signs a sign-in only for a browser session that may open the console now, and sends it only to the address registered in the resource, never to one that a request names. The answer is valid for five minutes, travels in a form and not in an address, and is in no log and no audit event. Each organization has its own signing key, sealed with `WERBOT_SECRET_KEY`; the public metadata show certificates only. Three things are left to the cloud. It ends its own session: a lock in Werbot stops only the next opening. It decides which account a person gets, and members change their `email` and `name` themselves: at Google go by the user ID. Azure gets the email, so its console opens only with a verified one; still give a binding for Azure only to people who need it ([idp-consoles.md](idp-consoles.md#which-account-a-person-gets)). It must drop the old certificate after a key has leaked, because a new key in Werbot alone does not stop the old one ([idp-consoles.md](idp-consoles.md#change-the-signing-key)).
- **Web applications: agents.** An agent uses the resource's own credential, and the check of each request holds it to reading, but messages after a WebSocket upgrade are neither checked nor masked. An agent opens a WebSocket only when a rule gives it `write`; with such a rule, turn `allow_websocket` off or refuse WebSockets to agents ([apps-presets.md](apps-presets.md#websocket-messages-are-not-checked)). Masking hides the preset's secret fields in JSON and the credential in response headers. In response bodies it hides the credential and values that look like secrets only while the organization masks agent output. Other formats and binary content are not covered ([apps-presets.md](apps-presets.md#what-agents-do-not-see)). Where it matters, give agents a separate resource with a credential that can only read.
- **Vault and OpenBao.** The server stores only the `vault://` reference and never sees the value. A gateway reads the value for each session and keeps it in that session's memory only: it is never cached, written to disk, logged, audited, recorded or put in the query log ([vault.md](vault.md#how-it-works)).

## Cross-origin requests

The server and `werbot-server web` refuse with `403` every changing request (any method but `GET`, `HEAD` and `OPTIONS`) that a browser sends from another origin. They read the `Sec-Fetch-Site` header, and compare `Origin` with `Host` when a browser does not send it. The refused request reaches no service. Another subdomain of the same site is another origin.

- **Clients that are no browser.** The CLI, agents, gateways, SCIM clients and webhooks send neither header and are not affected.
- **Trusted origins.** The server also takes requests from the origins of `WERBOT_PUBLIC_URL` and `WERBOT_WEB_URL`. With a [separate web UI](configuration.md#separate-web-ui) set `WERBOT_WEB_URL` to the address users open. `werbot-server web` trusts only its own origin: a proxy in front of it must keep the `Host` header, which is compared when a browser sends no `Sec-Fetch-Site` (plain `http://`, older browsers).
- **`/mcp`.** The MCP endpoint does its own `Origin` check and reads no cookie ([mcp-remote.md](mcp-remote.md)).
- **`/oauth/authorize`.** OAuth clients open it with `GET`; a cross-origin `POST` gets `403`.

These paths take requests from any origin. Each checks the caller itself and none uses the session:

| Path | Caller | Check |
|---|---|---|
| `/api/sso/{kind}/callback` | the browser, posted from the identity provider's page (SAML) | the signed answer of the identity provider |
| `/api/ee/scim/v2/` | SCIM clients | the SCIM token |
| `/api/ee/ssf/` | Shared Signals transmitters | the push token and the signed event |
| `/api/ee/teams/messages` | Microsoft Teams | the token of the bot service |
| `/api/ee/telegram/webhook/` | Telegram | the webhook secret |
| `/api/ee/itsm/jira/webhook/` | Jira | the HMAC signature |
| `/api/ee/cloud/stripe/webhook` | Stripe | the webhook signature |

## Local port

`werbot connect` listens on `127.0.0.1` only. A connection to a local port acts with your access: your login, your bindings and grants, your approvals. What else on the computer can use the port depends on its kind ([connect.md](connect.md)):

- **TCP ports on Linux** close a connection from a process of another user (the peer uid of the socket must be yours), so `sudo psql` or another user's process is refused. On macOS and Windows every local user can still connect, as with `ssh -L`.
- **`site` ports** take HTTP only from a client that sends the session token of this run, `wls_…` (`X-Werbot-Session` or `Authorization: Bearer`). It is random for each run, compared in constant time and removed before the request reaches the application. The `Host` must be the port on `127.0.0.1`, `localhost` or `[::1]` and an `Origin` the same origin, so a browser page of another site cannot use the port. Any other connection gets `403` and is closed at once, before it reaches the gateway; the token stops working when the run ends. `--exec` gives the token to one command only, in its environment ([connect.md](connect.md#sites)).
- **`kubernetes` ports** speak HTTPS with a certificate made for the run. Every request must send the token of the run, which a temporary kubeconfig holds until the run ends. The `Host` and `Origin` rules of a `site` port apply, with `https`. The gateway opens no stream to a cluster from any other port, `ssh -L` included ([connect.md](connect.md#clusters)).
- **UDP ports** have no connections and no peer check.
- The local port of an `elasticsearch` resource refuses every request with an `Origin`, `Sec-Fetch-Site` or `Sec-Fetch-Mode` header, so a browser page cannot use it ([elasticsearch.md](elasticsearch.md#connect)).
- The local port of an `mcp` resource accepts a request without `Origin` or with an `Origin` whose host is `127.0.0.1`, `localhost` or `[::1]`, on any port. A page from another site cannot use it, but a page served from this computer (a local development server, for example) can ([mcp-proxy.md](mcp-proxy.md#people)).
- `werbot connect --vnet` exposes the resource addresses to every local process, containers that the host NATs included ([vnet.md](vnet.md#security)).

Run `werbot connect` on a computer that you do not share when a port has no token, and stop it when you are done. Web applications in the browser need no local port: they go through the gateway [front](apps.md#sign-in) with their own login.

## SSH relay

With the [relay](gateway.md#relay) on, `GET /v1/ssh/{pool_id}` carries the SSH connection of a client through the server to a gateway of the pool.

- **End to end.** The server forwards the bytes of the SSH session and does not decrypt them. The gateway authenticates the client, checks MFA and the policy, and records the session as for a direct connection, with the transport `relay`. The client gets the host key of the gateway from the same server, so this protects against the network and a wrong gateway, not against a compromised server ([cli.md](cli.md#openssh-config)).
- **Bearer only.** The route opens for the Bearer token of a CLI login or of an agent run. A cookie, an MCP token or no token gets `401`. An agent run is checked at every open: an ended, paused, frozen or locked run gets `403`. A caller who still has to enroll a second factor gets `403` too, as on the API.
- **One answer.** A pool of another organization, an unknown or malformed id, a pool with the relay off and a pool with no online instance that serves the relay (capability `ssh-relay`) all get the same `404 not found`, so the answer tells nothing about pools.
- **Tickets.** The server asks one online instance to accept the connection with a ticket that is valid for 30 s, works once and carries the client address. The relay writes no audit event of its own; every session over it is audited.
- **Limits.** Opens per minute, streams per replica and the login time: [gateway.md](gateway.md#relay).
- **Client address.** The gateway sees the client address the server saw, for IP, country and network rules, the audit and the limits. Set `WERBOT_TRUSTED_PROXIES` when a proxy sits in front of the server or of `werbot-server web`; without it every client has the proxy address, so the rules judge the proxy and the requests without a token share one limit ([configuration.md](configuration.md#behind-a-reverse-proxy)).
- **Firewalls.** A firewall in front of the gateway no longer limits who can try to log in ([gateway.md](gateway.md#relay)): access rules decide. Turn the relay off for a pool that must stay behind its firewall.

## Gateway join tokens

A pool join token is reusable: `expires_in` from 1h to 8760h (default 24h) and `max_uses` from 1 to 1000 (default 10). A leaked token, before it is revoked, compromises one instance: a foreign instance receives the pool's host key and the resource credentials of the pool during user connections.

Mitigations:

- Keep `max_uses` and `expires_in` as small as the rollout allows.
- Check the instance list of the pool in the UI (hostname, IP, enrollment time).
- Revoke the token right after the rollout (Revoke).
- Delete an unknown instance (Delete instance): this closes its tunnel.
- Audit event `gateway.instance.enroll` carries the token id.

A wrong, expired, revoked and exhausted token give the same refusal. The system join token of `--with-gateway` has max uses 1. The token of the Add gateway page works once and for one hour; the install command carries it in its arguments ([gateway-install.md](gateway-install.md#where-the-token-can-be-seen)).

## CLI sessions and user certificates

`werbot login` ([cli.md](cli.md)) talks to the OAuth authorization server built into the server (`/oauth/`, `/.well-known/`). Every login is a CLI session (`cli_session`), and the CLI reaches gateways with short-lived SSH user certificates.

- **Use https.** Tokens are issued with `iss = WERBOT_PUBLIC_URL`. The server accepts an `http://` `WERBOT_PUBLIC_URL` (the quick start uses one), but then access and refresh tokens, authorization codes and device codes travel in clear text between the CLI and the server. Production needs an `https://` `WERBOT_PUBLIC_URL`, and the CLI must log in with `--server https://…`.
- **Login flows.** The browser flow uses PKCE (`S256`) and redirects only to `http://127.0.0.1:<port>/callback` or `http://[::1]:<port>/callback`; any other `redirect_uri` gets `400` without a redirect. Consent and device approval need a browser session (cookie): a CLI token cannot approve another login.
- **Device code phishing.** The consent and device pages show the client, the hostname the CLI reported and the client IP. Approve only a login you just started; the hostname is not verified.
- **Tokens.** An access token is an ES256 JWT for 10 minutes; the signing key is sealed with `WERBOT_SECRET_KEY` (or held in an Enterprise key store) and `/oauth/keys` publishes only public keys: the current one, and the next one during a rotation. A rotation sends `NOTIFY werbot_oauth_key_changed` without payload; every replica then reads the keys from the database again, also after it reconnects `LISTEN` (`internal/app/gateway_plane.go:146`). A CLI token acts with the member's full role on the API, like the web session. Every API request checks that its CLI session is live, so a revoked session stops at the next request.
- **Refresh rotation.** Each refresh returns a new refresh token. Presenting a used one again revokes the whole CLI session (`cli_session.revoke`, reason `refresh_reuse`). When the database does not confirm a new refresh token, the server asks again within the same request and gives out the token that is in force. When that fails too, or the response is lost on its way to the client, a retry with the old token ends the session the same way: run `werbot login` again.
- **Stored secrets.** Refresh tokens, authorization codes and device codes are stored only as SHA-256 hashes; they never appear in logs, audit data or error text.
- **Session lifetime.** An organization sets the idle timeout (`cli_session_ttl`, default 7 days) and the maximum age (`cli_session_max`, default 30 days) in Settings, General. Logout, revocation in the UI, a password reset or change (other CLI sessions), a new email when its link is followed (all CLI sessions) and removal from the organization end CLI sessions. A password reset or change, a new email, and a revoke of the member's sessions also end logins that wait for the second factor and approved CLI logins that have not fetched their tokens yet. An approved CLI login also ends when the browser session that approved it ends.
- **User CA.** Each organization has its own ed25519 user CA, sealed with the [key of the organization](organization-data.md#keys) (or a P-256 key in an Enterprise key store). A gateway accepts only certificates signed by the CA of its pool's organization (both keys during a rotation), with one principal (the login), inside their validity window and without critical options; the server then checks that the certificate's CLI session is live.
- **Certificates.** A certificate lives 1 hour and carries no MFA mark; an MFA rule records the factor on the server, per certificate ([mfa.md](mfa.md#openssh-werbot-ssh-werbot-connect)). There is no CRL: revoking a CLI session refuses the next gateway connection made with a still valid certificate, while open connections keep running. To end them too, lock the CLI session on the Locks page or with `LockService` (`target_type = cli_session`): its open connections close, usually within 2 seconds, its certificates and its application and cluster tokens open nothing, and it gets no new certificate or cluster token ([jit.md](jit.md#locks)).
- **Profile on disk.** The CLI keeps tokens, its ed25519 key and the certificate in `WERBOT_HOME` with mode `0600` (directories `0700`) and does not use the OS keyring. Protect that directory like `~/.ssh`.

## Email and password changes

- **A new email needs its link.** A new email on **Profile** asks for the current password and takes effect only through a link mailed to the new address, valid for 1 hour. Until then the old email stays, and the profile shows the new one as pending in sessions of the organization where the change was asked. A new request voids the older link, and so do a password reset or change, the removal of the person from that organization and a revoke of their sessions there.
- **Following the link signs the account out.** It sets the email, marks it as proved and ends every browser session of the account, the current one included, the CLI sessions with agent profiles and their runs, approved CLI logins, logins waiting for the second factor and open password reset links.
- **Mail is required.** Without mail delivery (`WERBOT_SMTP_HOST` empty) a new email is refused with `email delivery is not configured`. A password reset is not refused: its link goes to the log ([configuration.md](configuration.md#email)).
- **Free addresses only.** An account cannot take an address that another user has, or whose domain an organization other than the one of the request verified. The answer to the request does not say so: it is the same for every address, and the profile shows the new address as pending. The mailbox then gets a letter without a link: somebody asked for this address, and nothing has changed. When a link comes too late because somebody else has the address by then, the page says `email already in use`.
- **Letters name nobody.** Neither letter says who asked, since that may be a stranger.
- **Cancel a change.** **Cancel this change** on **Profile**, or `ProfileService/CancelEmailChange`, voids the link. A change that nobody confirms ends after 1 hour.
- **Limits.** An account asks for 5 changes an hour, and one mailbox gets 3 such letters an hour and 6 a day ([mfa.md](mfa.md#rate-limits)).
- **A reset tells nothing.** The request for a password reset has the same answer and does the same work whether or not the address has an account.
- **Credentials stay.** SSH keys and second factors stay after a password reset or change, also those added in a session of the old password. Check **Profile, SSH keys** and **Profile, Two-factor sign-in** after a reset.

## Just-in-time access

Requests, approvals, break-glass and locks: [jit.md](jit.md).

- **User locks.** A `user` lock ends gateway sessions; it does not block the user's API calls. To stop those too, remove the member from the organization.
- **Command text.** Audit data and logs of command approvals never carry the command, only its kind, classes and reasons; the approval stores the command's SHA-256. The approval of a `site` request shows the values of its query as sent; the query log and the audit log hide them. The approvers see the command in the email and on the Requests page.

## Support access

Staff of the installation get into an organization through [support access](support-access.md), for at most 4 hours.

- **Who decides.** An owner approves each request, with a fresh second factor if the owner has one or the organization requires it. Give every owner a second factor before you let support in. An [emergency access](support-access.md#emergency-access) starts without an owner, for at most 1 hour, emails every owner, and an owner can [turn it off](support-access.md#emergency-access).
- **An MSP.** The owners and admins of an MSP get into an organization that it created in the same way, with the same list. An owner can let them start without an approval ([msp.md](msp.md#who-lets-the-msp-in)); every enabled owner then gets an email, and recordings and live sessions are open without a decision.
- **Closed by default.** Support calls only the methods and paths of the [table](support-access.md#methods-and-paths). It changes no settings and reads no stored secret.
- **Visible.** The audit log marks what support causes, and writes a view of a recording or a live session before it shows anything.
- **Gateways.** A gateway that has lost its link does not learn of a revoke. Use the [lock mode](jit.md#lock-mode) `strict` where you let support in ([limits](support-access.md#limits)).
- **Outside its reach.** Whoever controls the server and the database of an installation, in Werbot Cloud the people who run it, does not need support access. No owner approves that, and the audit log of the organization does not show it ([support-access.md](support-access.md#who-controls-the-server)).

## Command policies

Classes, command rules, custom Cedar, command approvals and output masking: [policies.md](policies.md).
Folder rules and the command console read the command text, so they do not replace permissions on the host: [policies.md](policies.md#honest-limits), [ssh-hardening.md](ssh-hardening.md).

- **Command text at rest.** The command of a session is stored with the session, and a refused command in its `session.deny` audit event, a refused console line in its `session.command_denied` audit event (first 1024 bytes); owners and admins see both.
- **Custom `permit`.** A custom Cedar `permit` allows what it matches without a binding, so it can widen access. A `permit` without `principal is Werbot::User` applies to AI agents too.

## Audit export

Sinks: [audit-export.md](audit-export.md).

- **Secrets.** Webhook secrets, syslog client keys and OTLP headers are encrypted with the key of the organization ([organization-data.md](organization-data.md#keys)). Answers carry only `has_secret`; a generated webhook secret is shown once. Secrets never go into audit events, errors, logs, emails or the job queue.
- **No credentials in the URL.** A sink url with a user or password is refused: put a token into the OTLP headers or sign with the webhook secret.
- **Transport.** TLS 1.2 or later; `ca_pem` pins the receiver's CA. Plain `http://` and syslog without TLS only to a loopback host. Syslog takes a client certificate for mTLS. No proxy from the environment, no redirects.
- **Server-side requests.** The server dials the sink address an owner or admin enters. Unspecified, link-local (including cloud metadata `169.254.169.254`) and multicast addresses are refused after DNS; loopback and private addresses are allowed for local collectors and LAN SIEMs. **Send test** shows the receiver's error, so an owner or admin can learn whether an address on the server's network answers.
- **Integrity.** The `ocsf` format chains each event of a sink with SHA-256 (`record_integrity`); a receiver can detect a removed or changed event ([audit-export.md](audit-export.md#record-integrity)).

## AI agents

Agents act for a sponsor with a run token (1 hour) and an SSH key held in memory; their access is the sponsor's access cut down to a read-only baseline ([agents.md](agents.md)). In the shared profile mode `werbot mcp` and `werbot agent run` run the agent as the sponsor's OS user, so the agent can read the sponsor's `WERBOT_HOME` (refresh token, key, certificate) and act as the sponsor; a different `HOME` under the same OS user does not prevent it. Run untrusted agents as another OS user or in a container with an agent profile (`werbot agents profile create <agent> --dir <path>`, then `WERBOT_HOME=<path> werbot mcp`): its credential only starts runs of that one agent, so a leaked profile gives agent access, never the sponsor's, and revoking it stops its runs at the next request.

### Agents and runtime authorization

- **Attribution.** The CA signs each agent certificate with the extensions `werbot-agent@werbot.com` and `werbot-run@werbot.com` (agent id and run id, both or neither). The gateway reads them from the certificate, so a client cannot claim to be another agent or run.
- **Rights.** An agent has the sponsor's rights cut down to the agent's own rights, on top of the read-only baseline ([agents.md](agents.md#what-an-agent-may-do)).
- **Fail closed.** A command that needs an approval and gets no answer before `command_approval_ttl` is denied with `Approval timed out`. An agent's command (or PostgreSQL query) waits at most 50 seconds: the gateway then refuses it with `Approval required <id>: <url>; rerun after approval` (`werbot: approval required …` on PostgreSQL), the request stays pending, and the held command never runs. A timeout is never an approval.
- **Masking.** Output masking hides secrets from an agent and from the screen. It is no defence against a malicious insider: the recording keeps the original ([policies.md](policies.md#output-masking)).
- **Kill switch.** A lock stops an agent, a run, all agents of a user or all agents of the organization ([agents.md](agents.md#kill-switch)).

### Stream relay

- The internal listener (`WERBOT_INTERNAL_ADDR`) accepts mTLS only, with client certificates of the internal CA.
- Each server replica has the certificate common name `server:<instance_id>`. The listener refuses any other name.
- Do not publish the listener outside the private network ([scaling.md](scaling.md#internal-listener)).

### Approvals and phishing

- A step-up or an SSH MFA confirmation takes a one-time code: a TOTP code works once, and a recovery code does not step up ([mfa.md](mfa.md)).
- The confirmation page shows the resource, the gateway, the client IP and the code. Compare them with the prompt in your terminal before you confirm.
- Only the user of a challenge can confirm it.
- For an agent run, a pending or recent approval is reused only within the same run, for the same requester, resource and command, matched by the SHA-256 of the command text. Another command needs its own approval.
