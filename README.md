<p align="center">
  <img src="web/static/logo.svg" alt="Werbot" width="88">
</p>

<h1 align="center">Werbot</h1>

<p align="center">
  <b>The open-source access gateway for people and AI agents.</b><br>
  Every command authorized. Every session recorded. No password handed out.
</p>

<p align="center">
  <a href="https://github.com/werbot/werbot/actions/workflows/ci.yml"><img src="https://github.com/werbot/werbot/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/werbot/werbot/releases"><img src="https://img.shields.io/github/v/release/werbot/werbot" alt="Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-AGPL--3.0-blue" alt="License"></a>
  <a href="https://docs.werbot.com"><img src="https://img.shields.io/badge/docs-docs.werbot.com-f5c400" alt="Docs"></a>
  <a href="https://github.com/werbot/werbot/stargazers"><img src="https://img.shields.io/github/stars/werbot/werbot?style=social" alt="Stars"></a>
</p>

<p align="center">
  <a href="#quick-start-5-minutes">Quick start</a> ·
  <a href="#features">Features</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="https://docs.werbot.com">Documentation</a> ·
  <a href="docs/development.md">Development</a>
</p>

<p align="center">
  <img src="docs/images/sessions.png" alt="Sessions: every session with its user, command, risk classes and traffic" width="900">
</p>

## Why Werbot

- **One gateway for people and agents.** Engineers use `ssh`, `psql` or the web terminal; Claude Code, Codex and Cursor connect through MCP. Both go through the same rules.
- **No shared secrets.** Credentials stay sealed on the server and never reach the user. With the `ssh_ca` credential an SSH target gets a 5-minute certificate per session instead of a password.
- **A decision on every command.** The gateway sorts each shell command and SQL query into risk classes. Then it allows the command, denies it or waits for an approver.
- **Just-in-time access.** Request a resource for 2 hours with a reason; approvers decide, break-glass is audited, a lock ends sessions, usually within 2 seconds.
- **Proof of what happened.** Sessions are recorded with a signed hash chain, queries go to a query log, and audit events stream to your SIEM.
- **Self-hosted and open.** One binary or Docker Compose with PostgreSQL. AGPL-3.0 core, Apache-2.0 SDK, API and web UI.
- **Organizations kept apart in the database.** PostgreSQL row-level security in every edition shows each transaction only the rows of its organization; it needs PostgreSQL 18.7 or newer ([docs/database-roles.md](docs/database-roles.md)).

## Quick start (5 minutes)

You need Docker with Compose v2. Run in an empty directory:

```sh
export WERBOT_VERSION=v1.2.0
mkdir werbot && cd werbot
curl -fsSLO https://raw.githubusercontent.com/werbot/werbot/$WERBOT_VERSION/deploy/docker-compose.yaml
curl -fsSL https://raw.githubusercontent.com/werbot/werbot/$WERBOT_VERSION/deploy/.env.example -o .env
sed -i.bak \
  -e "s|^WERBOT_VERSION=.*|WERBOT_VERSION=$WERBOT_VERSION|" \
  -e "s|^WERBOT_SECRET_KEY=.*|WERBOT_SECRET_KEY=$(openssl rand -base64 32)|" \
  -e "s|^POSTGRES_PASSWORD=.*|POSTGRES_PASSWORD=$(openssl rand -hex 24)|" \
  .env && rm .env.bak
docker compose up -d --wait
```

Open http://localhost:8080 and create the first account. What runs, ports and volumes: [docs/install.md](docs/install.md#docker-compose).

> [!NOTE]
> On a remote server the login over plain `http://<ip>:8080` does not work (the session cookie is `Secure`): use an SSH tunnel or a TLS proxy, see [docs/install.md](docs/install.md#remote-access).

**Connect a client.** Add a resource and bind it to yourself. A new pool is reached through the server (the SSH relay), so it needs no SSH address; set one in the pool details (Gateways page; `localhost:2222` for the quick start above) for direct connections. Then run `werbot login --server http://localhost:8080` on your computer and continue with [docs/cli.md](docs/cli.md).

**Connect an AI agent.** Claude Code, Codex and Cursor connect through `werbot mcp`: they run commands and SQL queries (`db_query`, through a verified read-only database credential) as a run of your account, under a read-only baseline, with no SSH key or password of their own ([docs/agents.md](docs/agents.md)).

## Features

<table>
  <tr>
    <td width="50%" valign="top">
      <img src="docs/images/command-rules.png" alt="Command rules">
      <p><b>Command policies.</b> Risk classes for every shell command and SQL query, command rules (<code>deny</code> or <code>approval</code>), folder rules, a command console for interactive shells and custom Cedar (<a href="docs/policies.md">policies.md</a>).</p>
    </td>
    <td width="50%" valign="top">
      <img src="docs/images/access-request.png" alt="Access request">
      <p><b>Just-in-time access.</b> Requests with a reason and a duration, approval policies, four-eyes, break-glass with review, grants and locks; multi-step approval chains, PagerDuty on-call approvals, approvals from Slack, Microsoft Teams and Telegram, and Jira and ServiceNow tickets in the Enterprise edition (<a href="docs/jit.md">jit.md</a>).</p>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <img src="docs/images/agent-runs.png" alt="AI agent runs">
      <p><b>AI agents.</b> Each agent works as a run of a sponsor: limits on actions, duration and parallel runs, a timeline of tool calls, plan approval and a kill switch (<a href="docs/agents.md">agents.md</a>).</p>
    </td>
    <td width="50%" valign="top">
      <img src="docs/images/resources.png" alt="Resources">
      <p><b>Every kind of target.</b> SSH, telnet, TCP and UDP, PostgreSQL, MySQL and MariaDB, Redis, MongoDB, Elasticsearch, MCP servers and web applications, with labels, health checks and a web terminal (<a href="docs/connect.md">connect.md</a>).</p>
    </td>
  </tr>
</table>

### Databases

`postgres`, `mysql` (MySQL and MariaDB), `redis`, `mongodb` and `elasticsearch` resources: people use their own clients through `werbot connect`, and the gateway decides every query by its classes under the policy (command rules, approvals) and writes it to a query log with replay. AI agents log in only with a separate read-only credential (`agent_readonly`) whose rights the gateway verifies ([docs/databases.md](docs/databases.md)).

### Web applications

A `site` resource puts a web application (Grafana, an admin panel, an internal API) behind a gateway at `https://<slug>.<apps domain>`. People sign in to Werbot once and open it from the dashboard; the gateway checks the policy, adds the user's JWT or the resource's credential, removes headers the application could trust, and writes every request to a query log. [Presets](docs/apps-presets.md) for Grafana, Kibana, DigitalOcean, Hetzner and other applications know the dangerous paths: destructive cloud requests wait for an approval, and agents only read by default. Scripts use `werbot connect` or a token ([docs/apps.md](docs/apps.md)). An application that speaks OpenID Connect can sign people in with their Werbot account, with presets for Argo CD, Grafana, Harbor, Portainer and Rancher ([docs/idp.md](docs/idp.md)).

### MCP

MCP clients connect by URL to `<WERBOT_PUBLIC_URL>/mcp` with OAuth, and an agent can ask for one approval of all its steps with `propose_plan` ([docs/mcp-remote.md](docs/mcp-remote.md)). An `mcp` resource puts an MCP server (Jira, GitHub, an internal tool server) behind the gateway: people reach it with `werbot connect`, agents see its approved tools as `<resource>__<tool>`, and every tool call is checked, pinned and logged ([docs/mcp-proxy.md](docs/mcp-proxy.md)).

### Hosts without passwords

With the `ssh_ca` credential the gateway logs in to an SSH target with a certificate for one session: one principal, valid for 5 minutes, signed by a target CA separate from the user CA. `werbot host enroll` gives a host a host certificate, and resources with `host_cert_required` accept only that instead of trusting a key on first use ([docs/ssh-ca.md](docs/ssh-ca.md)).

### Recordings and audit export

Terminal sessions are recorded as asciicast with a signed hash chain, and the web UI replays them and shows whether the recording verifies ([docs/web-terminal.md](docs/web-terminal.md)). In the Enterprise edition moderated sessions wait until moderators watch them live in the browser, and a moderator can pause or end them ([docs/enterprise.md](docs/enterprise.md)). PII masking in the Enterprise edition hides card numbers, IBANs, e-mail addresses, phone numbers and national IDs in session output and database replies before the client, the recording and moderators see them ([docs/enterprise.md](docs/enterprise.md)). Recording retention in the Enterprise edition locks recordings in an S3 bucket with Object Lock (WORM) until a set date and keeps them under legal holds ([docs/enterprise.md](docs/enterprise.md)). Audit, session and query events go to a SIEM through webhook, syslog over TLS or OTLP sinks, in OCSF 1.9.0, CEF or native format, at least once and in order ([docs/audit-export.md](docs/audit-export.md)), and through native Splunk HEC, Elasticsearch, Microsoft Sentinel, IBM QRadar (LEEF) and Datadog sinks in the Enterprise edition ([docs/enterprise.md](docs/enterprise.md)).

### Access reviews and compliance

In the Enterprise edition, access review campaigns have reviewers keep or revoke each binding, team membership, grant and agent sponsorship on a schedule, and signers sign the finished run, which then never changes. Compliance reports build SOC 2, ISO/IEC 27001:2022 and PCI DSS 4.0 evidence from live data as printable HTML, CSV or JSON, and can disable members inactive for 90 days. Policy simulation shows which recorded decisions a draft policy would change before you apply it. The AI assistant uses your own LLM, a local OpenAI-compatible model included, to summarize sessions from masked structured events, explain approval risk, draft Cedar policies and search the audit log; it never decides access ([docs/enterprise.md](docs/enterprise.md)).

### Vault

A resource credential can be a `vault://` reference to HashiCorp Vault or OpenBao, and in the Enterprise edition a reference to AWS Secrets Manager, Google Secret Manager, Azure Key Vault, CyberArk Conjur and CCP, or Delinea Secret Server ([docs/enterprise.md](docs/enterprise.md)). The gateway reads the value when a session opens and keeps it only in that session's memory; when the target refuses a rotated credential, it reads the reference once more ([docs/vault.md](docs/vault.md)).

### Sign-in

Single sign-on with OpenID Connect ([docs/sso.md](docs/sso.md)), SAML 2.0 and LDAP/Active Directory in the Enterprise edition, SCIM 2.0 provisioning and OpenID Shared Signals (CAEP/RISC) in the Enterprise edition that disable a member and end their sessions within seconds ([docs/sso.md](docs/sso.md#disabling-a-member)), TOTP, passkeys and recovery codes, and MFA rules that ask for a second factor on SSH and in the web terminal ([docs/mfa.md](docs/mfa.md)).

One installation holds several organizations, each with its own members, identity providers and settings. The login page asks for the email first and offers the identity providers of the organization that verified its domain; people switch between their organizations in the web UI and the CLI, and an instance admin runs the installation ([docs/organizations.md](docs/organizations.md)). An instance admin can suspend an organization. An owner or an instance admin can delete it; it can be restored for at least 30 days before its data is removed ([docs/organizations.md](docs/organizations.md#suspend-delete-and-restore-an-organization)). An instance admin gets into an organization with support access: for at most 4 hours after an owner approves, or for at most 1 hour in an emergency that emails every owner ([docs/support-access.md](docs/support-access.md)).

## How it works

```mermaid
flowchart LR
  subgraph clients [People and agents]
    P["ssh, psql, werbot connect"]
    A["Claude Code, Codex, Cursor"]
    B["Browser: web UI, web terminal"]
  end
  subgraph server [werbot-server]
    S["Policies, approvals, locks<br/>credentials, audit, recordings"]
  end
  subgraph pool [Gateway pool]
    G["Gateway instances"]
  end
  subgraph targets [Targets]
    T["SSH and telnet hosts, databases<br/>TCP and UDP services, MCP servers"]
  end
  P -- "sessions" --> G
  A -- "MCP" --> S
  A -- "sessions" --> G
  B --> S
  G -- "mTLS tunnel" --> S
  G --> T
```

Sessions go through a gateway, which checks every command and records the session. A gateway talks to the server only over an mTLS tunnel it opens itself: the server never connects to a gateway, so gateways can run next to the targets in any network. Several server replicas and gateway pools scale out ([docs/scaling.md](docs/scaling.md)).

## Other ways to install

- Binary and systemd: [docs/install.md](docs/install.md#binary).
- Gateway on another host: one command on the Gateways page, **Add gateway**; the options are in [docs/gateway-install.md](docs/gateway-install.md), the model in [docs/gateway.md](docs/gateway.md).
- Web UI on its own host and domain: [docs/web.md](docs/web.md).
- Several server replicas and gateway pools: [docs/scaling.md](docs/scaling.md#cluster-example).

Releases and images are signed with cosign (keyless) and ship SBOMs. Commands: [docs/security.md](docs/security.md#verifying-releases).

## Documentation

All pages are on the documentation site: https://docs.werbot.com.

| Topic | Pages |
|---|---|
| Start | [install](docs/install.md) · [configuration](docs/configuration.md) · [upgrading](docs/upgrading.md) · [api-stability](docs/api-stability.md) · [sdk](docs/sdk.md) |
| Access | [jit](docs/jit.md) · [policies](docs/policies.md) · [ssh-hardening](docs/ssh-hardening.md) · [ssh-ca](docs/ssh-ca.md) · [mfa](docs/mfa.md) · [llm](docs/llm.md) · [sso](docs/sso.md) · [idp](docs/idp.md) · [idp-consoles](docs/idp-consoles.md) · [organizations](docs/organizations.md) · [msp](docs/msp.md) · [usage](docs/usage.md) · [cli](docs/cli.md) |
| Agents | [agents](docs/agents.md) · [mcp-remote](docs/mcp-remote.md) · [mcp-proxy](docs/mcp-proxy.md) |
| Sessions | [web-terminal](docs/web-terminal.md) · [connect](docs/connect.md) · [apps](docs/apps.md) · [apps-presets](docs/apps-presets.md) · [sftp](docs/sftp.md) · [vnet](docs/vnet.md) · [kubernetes](docs/kubernetes.md) · [kubernetes-sessions](docs/kubernetes-sessions.md) · [connectors](docs/connectors.md) |
| Databases | [databases](docs/databases.md) (PostgreSQL, MySQL, MariaDB) · [redis](docs/redis.md) · [mongodb](docs/mongodb.md) · [elasticsearch](docs/elasticsearch.md) |
| Operations | [gateway](docs/gateway.md) · [gateway-install](docs/gateway-install.md) · [web](docs/web.md) · [scaling](docs/scaling.md) · [database-roles](docs/database-roles.md) · [organization-data](docs/organization-data.md) · [audit-export](docs/audit-export.md) · [vault](docs/vault.md) · [failure-modes](docs/failure-modes.md) · [security](docs/security.md) |
| Enterprise | [enterprise](docs/enterprise.md) (editions, modules, license) |
| Migration | [migrate-from-boundary](docs/migrate-from-boundary.md) |

A demo stack is in [`deploy/demo/`](deploy/demo/). The MCP Registry entry is [`server.json`](server.json). Release notes: [GitHub Releases](https://github.com/werbot/werbot/releases).

## Support the project

If Werbot keeps a password out of a chat or an agent away from `rm -rf`, **[give it a star](https://github.com/werbot/werbot/stargazers)**. Stars help other teams find the project and tell us what to build next.

<p align="center">
  <a href="https://star-history.com/#werbot/werbot&Date">
    <img src="https://api.star-history.com/svg?repos=werbot/werbot&type=Date" alt="Star history" width="600">
  </a>
</p>

Found a bug or miss a feature? Open an [issue](https://github.com/werbot/werbot/issues).

## Contributing

Pull requests are welcome. Every commit needs a DCO sign-off (`git commit -s`): see [CONTRIBUTING.md](CONTRIBUTING.md). Building from source, local test data, the API overview and every test suite: [docs/development.md](docs/development.md).

## Security

Report vulnerabilities privately: [docs/security.md](docs/security.md#reporting-a-vulnerability).

## License

The core is licensed under AGPL-3.0-only (see `LICENSE`). `sdk/`, `proto/` and `web/` are licensed under Apache-2.0.
