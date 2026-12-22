# Vault and OpenBao

A resource credential can live in HashiCorp Vault or OpenBao instead of Werbot. The credential then holds a `vault://` reference, and the gateway reads the value from the organization's secret store when a session opens.

## How it works

- The server stores only the reference and the description of the store. It never connects to the store and never sees the value.
- A gateway of a pool the store is offered to reads the value after the access check and the session start: one read per session, and one more for each approved agent write that needs the write credential. The value stays in the memory of that session only. It is never cached, written to disk, logged, audited, recorded or put in the query log.
- Per store, each gateway instance keeps only its Vault token, the client and the KV mounts it has confirmed with their versions. It logs in when it has no token, not per session. A renewable token with a TTL is renewed in the background (`LifetimeWatcher`); when renewal ends (maximum TTL reached, renewal refused) the token is dropped and the next read logs in again. A `403` on a read drops the token and logs in once more; a second `403` refuses the session.
- OpenBao and Vault share one API, so one store kind (`vault`) serves both. Werbot is tested against OpenBao 2.7 and Vault 2.2.
- Only KV secrets (version 1 and 2) are read. The Vault SSH secrets engine is not supported: use the [`ssh_ca` credential](ssh-ca.md#the-ssh_ca-credential) for certificates. Dynamic credentials (the database secrets engine, leases) and other secret managers are not supported.

## Secret stores

Owners and admins manage stores on the web UI page **Organization → Secret stores** (`/settings/secret-stores`) or through `SecretStoreService` (`ListSecretStores`, `CreateSecretStore`, `UpdateSecretStore`, `DeleteSecretStore`). Creating, changing and deleting a store need a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions) when the user has one.

| Field | Rules |
| --- | --- |
| `name` | `^[a-z0-9-]{1,63}$`, unique in the organization. References use it, so it never changes after Create. |
| `kind` | `vault` (Vault and OpenBao), or another kind of `ListSecretStoreKinds` ([connectors.md](connectors.md#secret-store-references)). It never changes after Create. |
| `address` | `http://` or `https://` URL of the store, up to 2048 bytes, without credentials, query or fragment. The UI warns about `http://`. |
| `namespace` | Empty: none. Else up to 256 bytes of `/`-separated segments `^[A-Za-z0-9._-]{1,64}$`, not `.` or `..`, sent as `X-Vault-Namespace` ([Namespaces](#namespaces)). |
| `ca_pem` | Empty: the system roots. Else the PEM CA certificates the gateway trusts for the store, up to 65536 bytes. |
| `kv_mounts` | Up to 64 entries `{mount: 1 or 2}`, the KV version of a mount. Mounts not listed are detected ([KV mounts](#kv-mounts)). |
| `auth_method` | `jwt`, `kubernetes`, `approle` or `token` ([Login methods](#login-methods)). |
| `auth_config` | The keys of the method, values 1 to 256 bytes without control characters; `mount` follows the mount rule of references. An unknown key is refused. |
| `auth_secret` | Write-only, up to 4096 bytes: the `secret_id` of `approle` or the token of `token`. Required for these two methods; `jwt` and `kubernetes` refuse one. Answers carry only `has_auth_secret`. |
| `pool_ids` | 1 to 64 gateway pools of the organization. Only the gateways of these pools get the store and its login material. |

- **Auth secret on update.** An empty `auth_secret` keeps the stored one only when the method stays `approle` or `token` and `address` and `ca_pem` do not change. A change of the method to `approle` or `token`, of the address or of the CA needs the secret again, so a secret never follows a new destination.
- **Sealed.** The auth secret is sealed with the [key of the organization](organization-data.md#keys) and reaches a gateway through the tunnel only when it logs in.
- **Delete.** A store that a credential of the organization refers to cannot be deleted: `secret store is in use`. Change those credentials first.
- **Audit.** `secret_store.create`, `secret_store.update` and `secret_store.delete` with `name`, `kind`, `address` and `auth_method`; never the auth secret.

## Credential references

```text
vault://<store>/<mount>/<path>#<key>[?version=N]
```

For example `vault://main/secret/werbot/orders-db#password` reads the key `password` of the secret `werbot/orders-db` in the KV mount `secret`; `vault://main/secret/werbot/orders-db#password?version=3` pins version 3. The [policy](#login-methods) below grants exactly these paths.

- `store`: the store name. `mount`: one path segment `^[A-Za-z0-9._-]{1,128}$`, not `.` or `..`; nested mounts such as `team/kv` are not supported. `path`: up to 512 bytes, segments neither empty nor `.` or `..`, no `#`, `?`, spaces or control characters. `key`: 1 to 256 bytes without `#`, `?` and control characters. `version`: 1 to 2147483647, digits without leading zeros, KV v2 only. The whole reference is at most 1024 bytes.
- Set a reference on the resource's **Credentials** tab (mode **Reference**, also for the [agent credential](databases.md#agent-credential)) or with `ResourceService/SetCredential` and `ref` instead of `value`. `Resource.credential_ref` and `agent_credential_ref` show it; the reference is not a secret.
- Kinds: `password`, `private_key`, `client_cert` (the PEM certificate and key in one value), `api_key` and `headers` (a JSON object of strings). `ssh_ca` and `oauth_client_secret` are refused: `credential kind "<kind>" cannot be a reference`.
- On save the store must exist (`secret store not found`) and be offered to the resource's pool (`secret store is not available for the resource pool`). `?version` on a mount listed as KV v1 is refused: `version requires kv v2`. Werbot stores the canonical form and audits `credential.set` with `ref`.
- The value must be a string of 1 to 65536 bytes. A `private_key`, `client_cert` or `headers` value that does not parse refuses the session like a missing reference.
- **Rotation.** A new value in the store reaches the next session; running sessions keep the connection they opened. A session whose login the target refuses reads the reference once more ([rotation](connectors.md#secret-store-references)). A reference with `?version` keeps reading that version.

## KV mounts

- KV v2 reads `GET <mount>/data/<path>` (with `?version=N`), KV v1 `GET <mount>/<path>`. A deleted or destroyed version, a missing key and a value that is not a string are not found.
- Before its first read of a mount, a gateway confirms it with `GET sys/internal/ui/mounts/<mount>`. It accepts only a `kv` or `generic` mount at exactly `<mount>/` and keeps the answer in memory for the store. The version is the `kv_mounts` value when the mount is listed, else the reported `options.version`. Anything else, such as a namespace or another engine under that name, is not found.
- Mounts named `auth`, `sys`, `identity` or `cubbyhole` (any case) are refused before any request, so a reference never reads the gateway's own token or identity.
- The token must be allowed to look up `sys/internal/ui/mounts/<mount>`; the policy below grants it. When the lookup is forbidden, each read logs in again before it is refused, so fix such references or the policy.
- An answer larger than 1 MiB is refused.

## Login methods

`jwt` is the default and needs no static secret. The examples use the OpenBao CLI `bao`; the Vault CLI `vault` takes the same arguments. All of them use this policy, which reads one KV v2 mount `secret`:

```hcl
# werbot-read.hcl
path "secret/data/werbot/*" {
  capabilities = ["read"]
}
path "sys/internal/ui/mounts/secret" {
  capabilities = ["read"]
}
```

```sh
bao policy write werbot-read werbot-read.hcl
```

For a KV v1 mount `kv` grant `read` on `kv/werbot/*` and `sys/internal/ui/mounts/kv`. Keep the `default` policy on the tokens: it allows `auth/token/lookup-self`, which the [health check](#health) calls and the `token` method uses at login.

Owners and admins of the organization set references and resource targets, so they can use every value the store's Vault role can read. Grant the role only Werbot's credential paths, as this policy does.

### jwt

The server signs a short-lived workload JWT for the gateway instance; the store verifies it with the Werbot JWKS. Neither Werbot nor the gateway holds a static secret.

- Claims: `iss` = `WERBOT_PUBLIC_URL`, `sub` = `gateway:<pool id>/<instance id>`, `aud` = `auth_config.audience` (default `vault`), `werbot_pool`, `werbot_org`, `iat`, `exp` = `iat` + 300 s, `jti`. ES256 with the key of `<WERBOT_PUBLIC_URL>/oauth/keys`.
- The server issues it only to a gateway of a pool in the store's `pool_ids`.
- `auth_config`: `role` (required), `mount` (default `jwt`), `audience` (default `vault`).

```sh
bao auth enable jwt
bao write auth/jwt/config jwks_url="https://werbot.example.com/oauth/keys" bound_issuer="https://werbot.example.com"
bao write auth/jwt/role/werbot-gateway - <<'EOF'
{
  "role_type": "jwt",
  "user_claim": "sub",
  "bound_audiences": ["vault"],
  "bound_claims": {"werbot_pool": "<pool id>"},
  "token_policies": ["werbot-read"],
  "token_ttl": "1h",
  "token_max_ttl": "24h"
}
EOF
```

- `bound_issuer` is `WERBOT_PUBLIC_URL` exactly. The store must reach `jwks_url`. Behind a private CA, the Vault and OpenBao docs add `jwks_ca_pem`; the Werbot test stand does not use it.
- Always set `bound_claims` with `werbot_pool` (one role per pool) and a `bound_audiences` unique to this store. The JWT goes to the store's address: another store that trusts the same JWKS and audience would accept it for up to 5 minutes.

### kubernetes

The gateway sends the service account token of its pod, read on every login from `/var/run/secrets/kubernetes.io/serviceaccount/token`. `auth_config`: `role` (required), `mount` (default `kubernetes`).

The [embedded gateway](configuration.md#embedded-gateway) refuses this method with `credential store unavailable` and never reads the token, because it runs in the server's pod: an organization admin chooses the store address, and the server's identity must not go there. Only `WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true` allows it; standalone gateways are not affected (`internal/gateway/secrets/auth.go`).

```sh
bao auth enable kubernetes
bao write auth/kubernetes/config kubernetes_host="https://<api server>:6443" kubernetes_ca_cert=@k8s-ca.pem token_reviewer_jwt=@reviewer.jwt
bao write auth/kubernetes/role/werbot-gateway bound_service_account_names=werbot-gateway \
  bound_service_account_namespaces=werbot audience=vault token_policies=werbot-read token_ttl=1h
```

The token goes to the store's address. Give the gateway pod a dedicated service account without RBAC bindings. The reviewer (`token_reviewer_jwt`) and the projected token below follow the Vault, OpenBao and Kubernetes docs; the Werbot test stand does not test them. Give the store its own reviewer, so the gateway account needs none, and mount an audience-bound projected token at the default path:

```yaml
spec:
  serviceAccountName: werbot-gateway
  automountServiceAccountToken: false
  containers:
    - name: gateway
      volumeMounts:
        - name: vault-token
          mountPath: /var/run/secrets/kubernetes.io/serviceaccount
          readOnly: true
  volumes:
    - name: vault-token
      projected:
        sources:
          - serviceAccountToken:
              path: token
              audience: vault
              expirationSeconds: 600
```

### approle

`auth_config`: `role_id` (required, not a secret), `mount` (default `approle`). The `secret_id` is the store's `auth_secret`.

```sh
bao auth enable approle
bao write auth/approle/role/werbot-gateway secret_id_num_uses=0 token_period=1h \
  token_policies=werbot-read secret_id_bound_cidrs=<gateway CIDR> token_bound_cidrs=<gateway CIDR>
bao read -field=role_id auth/approle/role/werbot-gateway/role-id
bao write -f -field=secret_id auth/approle/role/werbot-gateway/secret-id
```

- `secret_id_num_uses=0`: every instance logs in with the same `secret_id` after a start and whenever its token ends.
- To rotate, create a new `secret_id`, save it in the store, then destroy the old one. Instances use the new one at their next login.

### token

A Vault token is the store's `auth_secret`; there is no `auth_config`. At login the gateway looks the token up; a renewable token with a TTL is renewed, one with TTL 0 is not. The UI warns: a static token does not rotate and works from anywhere it leaks to. Use it only where the other methods do not fit, with a periodic orphan token of the read policy:

```sh
bao token create -policy=werbot-read -period=24h -orphan -field=token
```

## Namespaces

`namespace` sends `X-Vault-Namespace` on every request, so mounts, policies and login methods are those of the namespace. Namespaces exist in OpenBao 2.3 and later and in Vault Enterprise; Vault Community has none, so leave the field empty there.

## Network and TLS

- Gateways connect to the store `address` (firewall: [gateway.md](gateway.md#firewall)). With `jwt` the store connects to `<WERBOT_PUBLIC_URL>/oauth/keys`.
- The gateway dials the store like a resource target: the [embedded gateway](configuration.md#embedded-gateway) refuses a store on its own host (loopback, link-local) unless `WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true`.
- For the same reason the embedded gateway refuses the [kubernetes](#kubernetes) method unless `WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true`: it never sends the server pod's service account token.
- The client reads no `VAULT_*` or `BAO_*` variable and no proxy variable (`HTTPS_PROXY`). A store reachable only through a proxy is not supported.
- Redirects are never followed and requests are never retried. TLS 1.2 or later; `ca_pem`, else the system roots.
- One read, with its login and mount lookup, has 5 seconds.
- With `http://` the token, the login material and the values cross the network in clear text. Use `https://` outside a trusted segment.

## Refusals

A reference that does not resolve refuses the new session. The session has started on the server, so it ends with `error` (no `session.deny`), and the user reads the text where other refusals appear: the terminal or command output, the web terminal, or the refused channel of `ssh -L` and `werbot connect`. A database resource (for example `postgres`) accepts the channel before the fetch and then closes it, so its client sees a closed connection; the reason is in the session's `error` and in `secret.fetch`.

| Text | Causes |
| --- | --- |
| `credential store unavailable` | The store does not answer within 5 s, a network or TLS error, `5xx`, `429`, any redirect, another `4xx` on a read, a refused login, no login material (for example no service account token), a store config the gateway cannot use. |
| `credential reference not found` | The store is not in the gateway's snapshot (not offered to the pool), `404`, a missing key, a value that is not a string, empty or over 65536 bytes, a deleted version, `?version` on KV v1, `403` again after a new login, a mount that is not KV or is reserved, a mount lookup refused with a `4xx` other than `429`, an answer over 1 MiB, a value that does not parse as its kind. |

- Running sessions keep running; resources with stored values keep working. An approved agent write in a running session reads its write credential again, so that write is refused while the store is down.
- Removing a pool from `pool_ids`, or moving a resource to a pool the store is not offered to, refuses its sessions with `credential reference not found`.
- A value the target refuses (a wrong password, a malformed API key) fails as a wrong stored value does.
- The gateway logs one warning per failed read in a session: `session: credential reference failed` with `session_id`, `store`, `mount`, `path` and `result` (`unavailable` or `not_found`), never the value or Vault's error text.
- Metric: `werbot_gateway_secret_fetches_total{result="ok"|"unavailable"|"not_found"}`.

## Health

On every probe pass (about 60 s) each prober instance checks the stores of the resources it probes, once per store, at most 8 at a time and 5 s each: it logs in when it has no token and looks the token up. It reads no value and audits nothing. A failure marks every resource of the pass that refers to the store `unhealthy` with `credential store unavailable`, whatever its target check said. `credential reference not found` shows only in the session refusal and in `secret.fetch`.

## Audit

Each distinct read of a session (the same store, mount, path, version and result) is one `secret.fetch` event, so repeated identical reads, such as the write credential of several approved writes, give one event: actor kind `gateway`, target the resource, data `store`, `mount`, `path`, `version` (0 is the latest) and `session_id`, plus `error` with the refusal text when the read failed. A session reports at most 64 distinct reads. The gateway sends them with the session end through its spool, and the server writes them with the first close of the session. Audit export sends them in the `audit` category ([audit-export.md](audit-export.md#sinks)).

Reads without a `secret.fetch` event:

- A session the server closed before the gateway's end arrived, for example `gateway_lost`, or a spool lost with the instance's disk.
- Reads outside a session: the [agent credential](databases.md#agent-credential) checks.
- A stored reference that does not parse (the server checks references on save).

## Agent credential by reference

An `agent_readonly` credential can be a reference. Its check reads the value when the resource is pending or its last check is 10 minutes old. A value changed in the store is checked again only then, while agent sessions already use it. A failed read skips the check: the status stays and the next probe pass retries.

## Enterprise

Cloud secret managers (AWS Secrets Manager, Google Secret Manager, Azure Key Vault), CyberArk, Delinea and dynamic credentials (the Vault database secrets engine, leases) are Enterprise features. Their references use their own schemes ([connectors.md](connectors.md#secret-store-references)), and gateways log in to them with the pool's [workload identity](gateway.md#workload-identity) or a stored secret.

## Upgrading

Upgrade every gateway before you set references: [upgrading.md](upgrading.md#vault-and-openbao).
