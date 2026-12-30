# SSH CA for targets

Werbot can log in to `ssh` targets with short-lived certificates instead of a stored password or key, and can check targets by their host certificates instead of trust on first use. This page covers both: the `ssh_ca` credential, the `host_cert_required` field and `werbot host enroll`.

## Two CAs

Every organization has three SSH CAs. The user CA signs the certificates of people and agents for the gateway ([cli.md](cli.md#certificates)). Two more are used between the gateway and the targets:

| CA | Signs | Trusted by |
|---|---|---|
| Target CA | one user certificate per session, for the gateway's login to the target | targets (`TrustedUserCAKeys`) |
| Host CA | the host certificates of enrolled hosts | gateways, on resources with `host_cert_required` |

The target CA is separate from the user CA: a certificate a person gets for the gateway never logs in to a target, and each CA rotates on its own. All three are ed25519 keys created on first use; the private keys are sealed with the [key of the organization](organization-data.md#keys) and never leave the server (`internal/identity/ca.go:58`). With Werbot Enterprise a CA key can live in a key store instead ([CA keys in a key store](#ca-keys-in-a-key-store)). Owners and admins see the public keys in Organization, Security, SSH CAs.

## The ssh_ca credential

An `ssh` resource takes the credential kinds `password`, `private_key` and `ssh_ca` (`internal/connector/ssh/ssh.go:23`). `ssh_ca` stores no value: the web form has no value field, and the API refuses any value with `ssh_ca takes no value` (`internal/credential/credential.go:95`).

For each session the gateway makes an ed25519 key pair in memory and sends only the public key to the server (`internal/gateway/sshconnector/clientconfig.go:90`). The server signs it (`internal/identity/ca_target.go:33`) only when:

- the session is open and served by the asking gateway instance;
- the resource is of type `ssh` and its primary credential is `ssh_ca`;
- the login is the resource `login`, or its `agent_login` for an AI agent session;
- the key is `ssh-ed25519`.

The gateway checks that the certificate is for its session key before it dials. Signing is one tunnel call with a 10 s deadline; when the server is unreachable or refuses, the connection does not open.

`agent_login` is the target login of AI agent sessions on an `ssh_ca` resource; empty means `login`. Point it at a narrow account ([ssh-hardening.md](ssh-hardening.md)).

The target must trust the target CA. `werbot host enroll` sets this up; on other hosts copy the target CA key from Organization, Security, SSH CAs (or the `ssh_ca` credential of the resource) into the file `TrustedUserCAKeys` names.

## What the target sees

| Field | Value |
|---|---|
| Type | user certificate |
| Principals | exactly one: the login |
| Key ID | `werbot:<session_id>` |
| Valid | from 1 minute before signing to 5 minutes after (`internal/platform/sshca/target.go:16`) |
| Extensions | `permit-pty`; `permit-port-forwarding` only when `port_forwarding` or `remote_forwarding` is on |
| Critical options | none; `source-address` is not set |
| Serial | 63 random bits, never 0 |

sshd logs the key ID, so `ID werbot:<session_id>` in the target's auth log leads to the session in Sessions.

The login is the principal. Without `AuthorizedPrincipalsFile` and `AuthorizedPrincipalsCommand` OpenSSH accepts the certificate when the login is one of its principals. When the host sets either option, that list decides: put the login there.

## Host certificates

With `host_cert_required` on an `ssh` resource the gateway accepts only a host certificate (`internal/gateway/hostcert.go:52`) that:

- is signed by the organization's host CA (the current key, and the next one during a rotation);
- names the host part of the resource address as one of its principals, byte for byte: case and the IPv6 form must match;
- is inside its validity window and its serial is not revoked.

A bare host key is refused and nothing is pinned; the user sees `SSH host key mismatch for <resource>`. A host certificate has the enrolled principals, the key ID `SHA256:<fingerprint>` of the host key, a validity of 30 days and a serial the host keeps across renewals.

Only gateways of this release or newer check host certificates. The server refuses to start a session on a `host_cert_required` resource through a gateway instance that does not report this capability: `gateway does not support host certificates; upgrade it`. Users of an older gateway see access denied; the server log names the cause (`tunnel: start session refused`, `internal/tunnel/rpc.go:135`). Upgrade every gateway before you turn the field on.

Without `host_cert_required` the resource uses trust on first use: the gateway offers no certificate algorithms (`internal/gateway/sshconnector/clientconfig.go:23`) and pins the plain host key, so a host that also has a certificate keeps the key pinned before.

## Enroll a host

Requirements: Linux, root, OpenSSH 8.2 or newer, sshd serving `/etc/ssh/ssh_host_ed25519_key`, and the `werbot` binary ([install.md](install.md#binary)). systemd is optional ([Without systemd](#without-systemd)).

1. An owner or admin opens Access, Hosts, tab Join tokens and creates a token: a name, labels for registered resources, the expiry (1 to 8760 hours, default 24) and the number of hosts (0 for no limit, at most 100000). The token `wht_…` is shown once; the server keeps only its SHA-256. The row menu revokes a working token; a revoked, expired or used-up token shows its state instead.
2. On the host, as root:

```sh
sudo werbot host enroll --server https://werbot.example.com --token-file -
```

Paste the token and press Ctrl-D, or pass a file with `--token-file /root/werbot-token`. The token is never a command-line argument.

What the command does, in this order:

1. Checks `--server` (`https://`; `http://` only for a loopback host) and reads the token (1 to 4096 bytes).
2. Checks sshd before any change: `sshd -t -f <config>` must pass, and `sshd -T -f <config>` must show `TrustedUserCAKeys` `none` or `/etc/ssh/werbot/target_ca.pub` and the host key `/etc/ssh/ssh_host_ed25519_key` (`internal/hostagent/sshd.go:23`). Errors: `sshd_config is invalid before changes: <out>`, `sshd_config already sets TrustedUserCAKeys <v>; merge it into /etc/ssh/werbot/target_ca.pub`, `sshd does not use /etc/ssh/ssh_host_ed25519_key`.
3. Picks the principals: the `--principal` values when given, else the FQDN (`hostname -f`), the hostname and every address except loopback and link-local ones (`internal/hostagent/hostagent.go:169`).
4. Signs the request with the host key, which proves the host holds it, and calls the server. The server allows 30 enrollments per minute per client IP, answers `invalid join token` for an unknown, revoked, expired or used-up token, and refuses a principal another active host holds: `principal <p> belongs to host <hostname>; revoke it first`.
5. Writes the files below, puts `Include /etc/ssh/werbot/sshd_werbot.conf` as the first line of `sshd_config` (once), and runs `sshd -t`. On failure every file is restored byte for byte and the command fails with `sshd -t failed, changes rolled back: <out>`. Nothing is written when the server refuses.
6. Reloads sshd with `systemctl reload sshd`, then `ssh`; it never restarts sshd. With `--no-restart`, or without a running systemd, it prints `reload sshd to apply` instead.
   `--no-restart` is kept in `host.json`, so the timer does not reload sshd after a renewal either: reload sshd after each renewal, or enroll without the flag.
7. Installs and starts the daily renewal timer. Without a running systemd it prints `systemd not found; run "werbot host renew" daily`.

| File | Mode | Content |
|---|---|---|
| `/etc/ssh/werbot/target_ca.pub` | 0644 | target CA keys (two during a rotation) |
| `/etc/ssh/werbot/ssh_host_ed25519_key-cert.pub` | 0644 | host certificate |
| `/etc/ssh/werbot/sshd_werbot.conf` | 0644 | `TrustedUserCAKeys` and `HostCertificate` for the two files above |
| `/etc/ssh/werbot/host.json` | 0600 | server, host id, principals, host CA keys |
| `/etc/systemd/system/werbot-host-renew.{service,timer}` | 0644 | `werbot host renew` daily, `RandomizedDelaySec=1h`, `Persistent=true` |

Writes are atomic, keep the mode and owner of a replaced file, and follow a symlinked `sshd_config`.

### Principals

`--principal` (repeatable) replaces the automatic list; it does not add to it. Pass it on hosts with shared names (`localhost.localdomain`, a cloud default hostname) or bridge addresses such as `docker0` (`172.17.0.1` exists on every Docker host): the first host to enroll holds such a principal and every other is refused. Put the name or address the gateway dials first.

### Register a resource

`--register --name <resource> --login <login>` also creates an `ssh` resource for the host: host = the first principal, port 22, `host_cert_required` on and the `ssh_ca` credential (`internal/inventory/host_enroll_tx.go:126`). `--label k=v` adds labels; the token's labels win. `--pool` picks the gateway pool; without it the organization's only pool is used.

Running `werbot host enroll` again is safe: the same host key keeps its host id, serial and resource and spends no use of the token. The token must still be unexpired and not revoked; a used-up token still works for a host that is already enrolled.

### Ansible

```yaml
- name: Enroll the host in Werbot
  become: true
  no_log: true
  ansible.builtin.command:
    cmd: werbot host enroll --server https://werbot.example.com --token-file - --principal {{ inventory_hostname }}
    stdin: "{{ werbot_join_token }}"
```

Keep `werbot_join_token` in Ansible Vault. A repeated run enrolls the same host again and changes nothing else.

### cloud-init

```yaml
write_files:
  - path: /root/werbot-token
    permissions: "0600"
    content: "wht_..."
runcmd:
  - [werbot, host, enroll, --server, "https://werbot.example.com", --token-file, /root/werbot-token, --register, --name, web-1, --login, deploy]
  - [rm, -f, /root/werbot-token]
```

User data is readable through the instance metadata service: use a token with a short expiry and a host limit.

### Without systemd

When systemd is not running (no `/run/systemd/system`, for example in a container), `werbot host enroll` and `werbot host renew` write the files, skip `systemctl`, print `reload sshd to apply` and `systemd not found; run "werbot host renew" daily`, and exit 0. Reload sshd yourself (for example `kill -HUP` of the sshd process) and run `werbot host renew` daily from cron or your scheduler.

### Socket-activated sshd

On Ubuntu 22.10 and newer sshd may run from `ssh.socket` with `ssh.service` inactive. Then `systemctl reload` fails: `werbot host enroll` still installs and starts the renewal timer, then exits non-zero with `reload sshd: <out>`. The host is enrolled and the written files stay (they passed `sshd -t`); each new connection starts sshd with them. The daily renewal on such a host also exits non-zero with `reload sshd: <out>` while `ssh.service` is inactive; the new certificate is written and the next connection uses it.

## Renewal

The timer runs `werbot host renew` daily. It asks the server for a nonce (32 bytes, valid 60 s, 10 per minute per host), signs it with the host key and gets a new certificate with the same principals and serial, plus the current target CA keys. It rewrites the certificate, `target_ca.pub` and `host.json`, runs `sshd -t` and reloads sshd (not on a host enrolled with `--no-restart`: reload sshd yourself after each renewal). A server error changes nothing on disk.

Errors: `host revoked`, `host key changed; run werbot host enroll` (the host key was replaced), `invalid renewal` (spent or expired nonce, bad signature) and `CA rotation changed; retry` (a rotation started meanwhile: run it again).

`werbot host status` prints the host id, server, principals, serial and expiry; it exits 1 when the certificate expired or ends within 7 days (`certificate expires in <d>`). The server emails every owner and admin once per certificate 7 days before it expires, with a link to Hosts.

## Rotation

Owners and admins rotate a CA in Organization, Security, SSH CAs; both steps ask for a fresh second factor ([mfa.md](mfa.md#fresh-mfa-for-admin-actions)).

- **Rotate key…** asks for a confirmation, then adds the next key; the CA is `rotating` and the card shows the steps: started, hosts renew (the number still pending), finish.
  - Target CA: sessions are still signed with the current key; renewing hosts get both keys in `target_ca.pub`. On hosts you did not enroll, add the next key to `TrustedUserCAKeys` by hand before you finish.
  - Host CA: gateways trust both host CA keys; renewals issue certificates of the next generation.
  - User CA: gateways trust both user CA keys at once; the next key signs CLI certificates one minute after the start (`RotationSettle`, `internal/identity/oauth/settle.go:8`), when every gateway already has it. No host is pending.
  - OAuth signing key (only [instance admins](organizations.md#instance-admins) who are owners or admins of the current organization see this card): `/oauth/keys` serves both keys; the next key signs tokens one minute after the start. Relying parties that pin the JWKS (for example an uploaded JWKS in GCP workload identity federation) must load the new key from `/oauth/keys` within that minute.
- **Finish rotation** makes the next key current and drops the old one. It waits until no host is pending (Hosts shows `Renew pending`) or 72 hours passed since the start (`internal/identity/rotation.go:21`); else it fails with `<n> hosts not renewed`. Run `werbot host renew` on pending hosts to finish sooner.
- The user CA finishes 1 hour 1 minute after the start (one minute plus the 1-hour lifetime of user certificates), else `user certificates signed by the previous key are still valid`; the OAuth key finishes 16 minutes after the start (one minute plus `OAuthKeyGrace`, 15 minutes, `internal/identity/oauth/rotation.go:28`), else `tokens signed by the previous key are still valid`.
- **Finish anyway…** (shown while hosts are pending inside the 72 hours) asks for a confirmation and finishes at once (`force`). Hosts that never renewed then lose the target CA they trust (target CA) or fail `host_cert_required` (host CA) until their next renewal: `werbot host renew` (the daily timer runs it) authenticates with the host key alone and installs the current keys. No new join token is needed.

An enrollment or renewal that overlaps the start of a rotation may fail with `CA rotation changed; retry`.

## CA keys in a key store

With Werbot Enterprise and the `kms` feature an organization's user, target and host CA keys, and the installation's OAuth signing key, can live in a key store: AWS KMS, Google Cloud KMS, Azure Key Vault or Managed HSM, or an HSM over PKCS#11. The private key never leaves the store; Werbot keeps the key's reference and public key. Owners and admins set up the organization's key stores (one per kind) in Organization, Security, Key stores (`/settings/key-stores`; customer guide: [Key stores](https://docs.werbot.com/enterprise/kms/)).

A key moves into a store, and back, by rotation: **Rotate key…** shows a **Key store** field (**Built-in key** or a configured store) when the organization has a key store. The OAuth key takes keys only from the stores of the organization the instance admin rotates it in. A store key is always ECDSA P-256 (`ecdsa-sha2-nistp256`; JWK `EC`, `P-256`, `ES256`); built-in keys stay ed25519 (CAs) and ES256 (OAuth).

Before a rotation starts the server creates the key `werbot-<purpose>-<UTC yyyymmddthhmmss>` in the store, signs `werbot key store self-check` with it and verifies the signature (`internal/platform/keystore/keystore.go:83`). Any failure refuses the rotation before anything changes:

| Cause | Answer |
|---|---|
| kind not registered | `unknown key store "<kind>"` (InvalidArgument) |
| `kms` not licensed | `feature not licensed` (PermissionDenied) |
| license expired | `license expired` (FailedPrecondition); rotations to a built-in key and finishing need no license |
| store error or timeout | `key store unavailable` (Unavailable) |
| not a P-256 key | `key store returned a non-P-256 key` (InvalidArgument) |
| signature does not verify | `key store self-check failed` (InvalidArgument) |

Signing and finishing follow [Rotation](#rotation): the target CA signs with its current key until finish, the host CA with the next key, the user CA and the OAuth key with the next key one minute after the start.

Only the server signs: a gateway gets each target certificate from the server (`SignTargetCert`), and no key, store credential or signature cache exists elsewhere. Each certificate or token costs one store signature; signatures are never cached. A connection to an `ssh_ca` resource whose target CA is in a store takes about 30 ms plus the store's round trip, typically 10 to 50 ms per signature. One signature waits at most 5 s (`internal/platform/keystore/keystore.go:31`).

When the store cannot sign (error, timeout, kind no longer registered, `kms` not enforced) certificates and tokens of that key are refused with `key store unavailable` (Unavailable): new `ssh_ca` sessions, `werbot` user certificates, host enrollments and renewals, and OAuth tokens. No built-in key signs instead. Running sessions keep running, and certificates and tokens issued earlier still verify: checking them needs no store call. While the license is expired but enforced, store keys keep signing. `werbot_key_store_sign_seconds{kind}` and `werbot_key_store_sign_errors_total{kind}` count the signatures ([scaling.md](scaling.md#metrics)).

Werbot never deletes a key in a store. After **Finish rotation** the previous store key stays in the store; a key made for a rotation that then failed is logged as `orphaned key store key` with its kind and reference (`internal/identity/rotation_keystore.go:61`). Delete such keys in the store when nothing needs them.

Store request limits apply to the signatures of all organizations using the same account, project or vault. Defaults at the time of writing: AWS KMS 1,000 ECC `Sign` requests per second per account and Region, shared with other ECC operations; Azure Key Vault 2,000 transactions per 10 seconds per vault for HSM ECC P-256 keys (4,000 for software keys); Google Cloud KMS about 666 HSM EC P-256 signatures per minute per Region (3,000,000 HSM tokens per minute at 4,500 tokens each; software keys about 60,000). Check the provider's current quotas against your session start rate.

## Revocation

Hosts, Revoke ends the host's certificates for good:

- the serial reaches every gateway within seconds, and resources with `host_cert_required` refuse the host;
- the host can neither renew nor enroll again with that host key (`host revoked`); its principals become free for another host.

Revocation acts only on host certificate checks. The host keeps trusting the target CA until you remove `/etc/ssh/werbot/` and the `Include` line, so an `ssh_ca` resource without `host_cert_required` still logs in to it. To cut access, also remove the resource or its credential. To bring the machine back, give it a new ed25519 host key and enroll it again.

## Limits

- `werbot host` runs on Linux only and as root: `host <sub> is supported on linux only`, `werbot host must run as root`.
- OpenSSH 8.2 or newer; only the ed25519 host key gets a certificate.
- No KRL on hosts: a revoked host is not told to refuse target certificates. Target certificates live 5 minutes.
- Target certificates carry no `source-address`.
- Principals match exactly, byte for byte.
- A gateway instance can get certificates for the open sessions it serves, each for 5 minutes and one login. This is the trust a gateway already has: it receives the password and key credentials of its sessions.
- `AuthorizedPrincipalsFile` and `AuthorizedPrincipalsCommand` on a host override "login = principal".
