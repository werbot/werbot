# Kubernetes clusters

A `kubernetes` resource puts a cluster behind a gateway. People run `kubectl` against `https://<slug>.<apps domain>`. The gateway checks access, signs in to the API server with its own credential, [impersonates](#rbac) the user and writes each request to the [journal](#journal). The user does not get the gateway's credential.

This version passes ordinary API requests, watches and followed logs included. It does not pass `exec`, `attach`, `cp` or `port-forward` ([Limits of this version](#limits-of-this-version)).

We have not tried this against a real cluster, and we claim no Kubernetes or `kubectl` version as tested. Also not verified by us: DNS, the wildcard certificate, load balancers, `werbot kube` on Windows, Lens and k9s.

## Add a cluster

1. Give the gateway pool an [apps domain](apps.md#apps-domain) with its wildcard certificate, and point `*.<apps domain>` at the https front of its gateways.
2. Create a resource of type `kubernetes` in that pool.
3. In mode `kubeconfig`, add the kubeconfig on the Credentials tab.
4. Give people access to the resource (action `kubernetes.connect`).

| Field | Meaning |
| --- | --- |
| `mode` | `in_cluster` (the default) or `kubeconfig` ([Modes](#modes)). |
| `server` | Mode `kubeconfig`: the `https` URL of the API server, without user, query or fragment, at most 2048 bytes. |
| `ca_pem` | Mode `kubeconfig`: the PEM certificates that verify the API server, at most 16 384 bytes. Empty: the system roots. |
| `slug` | The subdomain: one DNS label, unique in the pool. Empty: the resource name, which must then be a valid label. |
| `group_map` | Cluster groups by team ([Groups](#groups)). |
| `allow_system_groups` | Allow groups that start with `system:`. |

## Modes

The gateway reaches the API server only through its own dialer. It ignores the proxy variables of its process, verifies the server certificate (there is no option to skip that) and does not follow redirects. The health check asks `/version` without a credential, so any answer counts as healthy. The modes `eks`, `gke` and `aks` are refused.

### in_cluster

The gateway runs in the cluster it serves and uses the service account of its pod. It reads the token again for every request. `server` and `ca_pem` stay empty.

Only a gateway with its own pod identity may use this mode. The [embedded gateway](gateway.md#embedded-gateway) runs in the pod of the server, so there an organization administrator would act with the rights of the server. It answers `gateway cannot use its own cluster identity`. So give the cluster a pool of its own. In the pool `local` the gateway you install would share the pool with the embedded one, which refuses this mode, so requests and health checks fail whenever they meet it.

`WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true` on the server lifts the refusal, as it does for [secret stores](configuration.md#embedded-gateway).

Do not use a secret store with the [`kubernetes` method](vault.md#kubernetes) in the same pool: the gateway would send the store the token that may impersonate users.

### kubeconfig

The gateway runs anywhere that reaches `server`. It takes only the credential of the kubeconfig's current context (or of its only context): an embedded `token` or an embedded client certificate and key. It ignores the `cluster` section; the address and the CA come from the resource.

Saving the credential refuses a kubeconfig that:

- runs a program (`exec`) or an auth provider;
- points at files (`tokenFile`, `client-certificate`, `client-key`);
- uses a user name and password, or `as`, `as-uid`, `as-groups` or `as-user-extra`;
- has both a token and a certificate, or neither;
- has no current context, or two users or two contexts of one name;
- is over 64 KiB, or uses YAML anchors, merge keys, `%TAG`, a second document, a key written twice or more than 256 keys in one mapping.

## RBAC

The API server sees these headers. The gateway first removes the client's `Impersonate-*`, `Authorization` and `X-Remote-*` headers.

| Header | Value |
| --- | --- |
| `Impersonate-User` | `werbot:<login>` |
| `Impersonate-Uid` | The Werbot user id. |
| `Impersonate-Group` | The [mapped groups](#groups). |
| `Impersonate-Extra-werbot.io%2Fsession` | The Werbot session id. |

What the user may do is decided by the cluster's RBAC for `werbot:<login>` and the groups. Kubernetes adds the group `system:authenticated` to every such user, so rights bound to it apply too.

Werbot does not limit what the cluster's RBAC allows. A role that lets a user read Secrets, create service account tokens or approve certificate requests gives that user a credential that works without Werbot, past its rules and its journal. Do not bind such roles to people, and let only the gateway reach the API server where you can.

The gateway's own account needs only the right to impersonate:

| Rule | Constrained (Kubernetes 1.36 and later) | Legacy (below 1.36) |
| --- | --- | --- |
| `users` | `authentication.k8s.io`, verb `impersonate:user-info` | core group, verb `impersonate` |
| `groups`, limited by `resourceNames` | `authentication.k8s.io`, `impersonate:user-info` | core group, `impersonate` |
| `uids`, `userextras/werbot.io/session`, `userextras/werbot.io/approval` | `authentication.k8s.io`, `impersonate:user-info` | `authentication.k8s.io`, `impersonate` |
| What impersonated requests may do | `*/*`: `impersonate-on:user-info:<verb>` per allowed verb; non-resource URLs: `impersonate-on:user-info:get` | No such rule. |

The chart also grants `create` on `selfsubjectaccessreviews`. This version uses neither that rule nor the `approval` extra. The rules follow the Kubernetes documentation and source; on a cluster they are not verified by us.

Keep the gateway's credential secret: whoever holds it can act as any user. The chart does not limit the `users` rule by name, because RBAC has no patterns; in your own ClusterRole you can list each `werbot:<login>` in `resourceNames`. Groups stay limited to the listed names. Keep the namespace of the gateway, or of the token Secret, closed: whoever may read Secrets, create pods or create service account tokens there can take the credential.

### Groups

Each entry of `group_map` names a team, or everyone, and 1 to 32 groups; a resource has at most 64 entries. A user gets the groups of everyone and of their teams. A group that starts with `system:` is refused unless `allow_system_groups` is on: Kubernetes itself gives rights to such groups. Every mapped group must also be in the `resourceNames` of the `groups` rule.

Bind roles to groups, not to `werbot:<login>`: the login of a deleted user can be given to another person.

When a user's teams or the map change so that the groups differ, the running sessions end. So do they when `mode`, `server` or `ca_pem` change.

### A least-privilege kubeconfig

For mode `kubeconfig`, create an account that may only impersonate. This example is for Kubernetes 1.36 and later with the group `developers`; below 1.36 use the legacy column.

```yaml
apiVersion: v1
kind: ServiceAccount
metadata: {name: werbot, namespace: kube-system}
---
apiVersion: v1
kind: Secret
metadata:
  name: werbot-token
  namespace: kube-system
  annotations: {kubernetes.io/service-account.name: werbot}
type: kubernetes.io/service-account-token
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: werbot-impersonate}
rules:
  - {apiGroups: ["authentication.k8s.io"], resources: ["users", "uids", "userextras/werbot.io/session"], verbs: ["impersonate:user-info"]}
  - {apiGroups: ["authentication.k8s.io"], resources: ["groups"], resourceNames: ["developers"], verbs: ["impersonate:user-info"]}
  - apiGroups: ["*"]
    resources: ["*"]
    verbs:
      - impersonate-on:user-info:get
      - impersonate-on:user-info:list
      - impersonate-on:user-info:watch
      - impersonate-on:user-info:create
      - impersonate-on:user-info:update
      - impersonate-on:user-info:patch
      - impersonate-on:user-info:delete
      - impersonate-on:user-info:deletecollection
  - {nonResourceURLs: ["*"], verbs: ["impersonate-on:user-info:get"]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: werbot-impersonate}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: werbot-impersonate}
subjects: [{kind: ServiceAccount, name: werbot, namespace: kube-system}]
```

Upload a kubeconfig with the token of that Secret, decoded from base64. By the Kubernetes documentation (not verified by us) such a token does not expire on its own: delete the Secret to revoke it, and replace the credential to rotate it.

```yaml
apiVersion: v1
kind: Config
current-context: werbot
contexts: [{name: werbot, context: {user: werbot}}]
users: [{name: werbot, user: {token: "<token>"}}]
```

## Install

For mode `in_cluster`, install the gateway into the cluster with the chart `werbot-gateway`. In mode `in_cluster` the resource form of the web UI shows the command after **Create join token**; the token works once. The command has this form:

```sh
helm install werbot-gateway oci://ghcr.io/werbot/charts/werbot-gateway \
  --set serverURL=https://werbot.example.com --set joinToken=<token> \
  --set kubernetes.inCluster=true --set https.enabled=true --set service.enabled=true \
  --set-json 'kubernetes.groups=["developers"]'
```

It may also pin the chart version or the image, by the edition and version of the server. We have not verified that a published chart carries these values, and Helm ignores values a chart does not know. The install notes name the RBAC variant when the values took effect. You can also install from the repository: use `./deploy/helm/werbot-gateway` in place of the `oci://` address and add `--set image.tag=v<server version>`, because the chart in the repository names no released image. For Enterprise also set `image.repository=ghcr.io/werbot/werbot-ee`, for your own build your repository.

| Value | Default | Meaning |
| --- | --- | --- |
| `kubernetes.inCluster` | `false` | A service account for the pod and a ClusterRole that may impersonate. |
| `kubernetes.groups` | `[]` | The groups the gateway may impersonate: every group a resource maps. |
| `kubernetes.rbac` | `auto` | `constrained` or `legacy` force a variant. |
| `kubernetes.impersonateVerbs` | all eight | Constrained only: any of `get`, `list`, `watch`, `create`, `update`, `patch`, `delete`, `deletecollection`. |
| `https.enabled`, `https.port` | `false`, `8443` | The https front of the pod. |
| `service.enabled`, `service.type` | `false`, `LoadBalancer` | A Service on port 443. Needs `https.enabled`. |

- `auto` picks the constrained rules from the version Helm renders with. A GitOps tool that renders without the cluster's version can pick the wrong variant: set `kubernetes.rbac`. On 1.36 or later with the feature `ConstrainedImpersonation` off, set `legacy`.
- A group added to a resource later must also reach the installed chart, else the API server refuses the request. Run `helm upgrade` with the chart version you installed and the full list, not `helm install` again: `helm upgrade werbot-gateway <chart> --reuse-values --set-json 'kubernetes.groups=["developers","ops"]'`.
- When the installed release comes from a chart without these values, use `--reset-then-reuse-values` or a values file instead of `--reuse-values`, which keeps the new modes off.
- Point `*.<apps domain>` at the Service. Outside `ClusterIP` the chart sets `externalTrafficPolicy: Local`, so the pod sees the client address when the load balancer keeps it (not verified by us).
- With the front on, the pod also serves `/readyz` and `/metrics` on port 9090 without authentication: restrict it with a NetworkPolicy.
- `/readyz` answers `503` at `WERBOT_GATEWAY_MAX_SESSIONS` (default 10 000) and without the server tunnel, and the pod then leaves the Service. With one replica new connections fail, also those for running sessions.
- With several replicas the join token needs that many uses: create it under **Gateways**.

## Sign in with kubectl

```sh
werbot login --server https://werbot.example.com
werbot kube login prod          # the resource name
kubectl get pods
```

`werbot kube login <cluster>` asks for a second factor when a rule needs one, takes a token, and writes the cluster, user and context `werbot-<cluster>` into your kubeconfig, then makes that context current. The file is `--kubeconfig`, else the first of `KUBECONFIG`, else `~/.kube/config`. The error `apps domain is not configured` means step 1 of [Add a cluster](#add-a-cluster) is missing.

The user entry is an exec plugin: `kubectl` runs `werbot kube credentials --cluster <id>`, which answers from a cache in your [profile](cli.md#profiles) (`kube/<id>.json`, `0600`) or asks the server. It never prompts.

What happens to the kubeconfig:

- Entries Werbot does not own stay, with their comments and order. Blank lines and indentation are not kept, and a JSON file stays in JSON style.
- The whole `user` entry of `werbot-<cluster>` is replaced; comments inside it are lost.
- Fields you added to the `werbot-<cluster>` cluster, such as `certificate-authority-data` for a private CA of the apps domain, stay while the address is the same. A new address starts the entry anew, comments included.
- The context keeps its namespace and other fields.
- A cluster of the same name on a second Werbot server replaces the first: use one `--kubeconfig` file per server.
- A comment inside the brackets of a list written as `[ ]` can be lost. CRLF line ends and a byte order mark are not kept.
- A file with a trailing `---`, a duplicate key, or an anchored entry that would change is refused and left as it is.
- Werbot replaces the file atomically under `<file>.lock`, with mode `0600` or stricter; a symbolic link stays a link. If you run the command under `sudo` with your home directory, root owns the file afterwards.

The plugin records the absolute path of `werbot`: run `kube login` again after you move or update the binary to another path. The cache compares the server's expiry with your clock, so keep the clock synchronised: a slow one can reuse a dead token, a fast one asks for a new token every time.

## werbot connect

[`werbot connect prod`](connect.md#clusters) opens a local HTTPS port for the cluster and prints a kubeconfig of its own, which is removed when the command ends. `werbot connect --exec k9s prod` runs a command with `KUBECONFIG` set to it. These requests go through the SSH entry of the gateway, so they need no apps domain.

The port asks for the token in that kubeconfig. The gateway opens a stream to a cluster only from such a port: it refuses `ssh -L`, and `werbot connect --vnet` gives a cluster no address. This keeps other users of the computer out by default. It does not stop a person from passing their access on.

## Tokens, sessions and access

A token lives at most 1 hour, less when the resource's `max_duration` is shorter or your CLI session ends sooner, by idle time too. `kubectl` then gets a new one. All requests with one token share one session on a gateway instance; each instance that serves the token opens its own. `kubectl` sends it as `Authorization: Bearer`. A script may instead send a CLI access token in `Werbot-Token` ([CI](apps.md#ci-and-agents)). A browser cookie never opens a cluster.

| Event | New requests | Open watch or followed log |
| --- | --- | --- |
| The session is terminated | `401`; run `werbot kube login` again (the cache may still hold the dead token) | Ends |
| `werbot logout`, or the CLI session is revoked | `401` within 30 seconds | Goes on until another request with the same token is refused, or for one of the reasons below |
| A lock on the user, team, resource or CLI session | Refused; a locked CLI session gets no token | Ends |
| A binding or grant ends, the user leaves the organization, or a schedule or network rule stops it | Refused | Ends at the expiry, or with the next policy snapshot, within 60 seconds |
| The token expires | `kubectl` gets a new one | Goes on, as after a logout |
| No activity for the idle timeout (1 hour unless the resource sets one) | A new session | Ends: a quiet watch brings nothing |
| The session reaches its maximum duration | A new session | Ends |
| The groups or the cluster address change | A new session | Ends |
| The server is unreachable | Pass for up to 30 seconds in an open session, then `503`; a new session or token is refused at once | Goes on, except under [`lock_mode` `strict`](gateway.md#lock-mode-and-clock) |

Terminating ends the session of one gateway instance; the token stops working on the others within 30 seconds, but a watch open there goes on like after a logout. The user can run `werbot kube login` again: to keep someone out, use a [lock](jit.md#locks).

A replaced kubeconfig credential serves the next session; a running one keeps the old.

A rule that asks for a fresh second factor applies when a session opens. The front cannot ask: the request gets `403`, and `werbot kube login` lets you step up. Command, class and path rules and command approvals do not apply to API requests. Custom Cedar policies see `context.kind` `http` (or `stream`). A cluster under a moderation rule is refused. Under a PII output rule its answers are masked ([PII rules](#pii-rules)).

AI agents cannot use clusters: no token is issued to them, and the gateway answers their requests with `403`, whatever the policy says. Where a custom policy lets an agent's session open, the refused session holds a slot until it idles out and writes no journal line. This holds for sessions of an agent. A program that runs as your OS user, such as an agent in the [shared profile mode](agents.md#shared-the-sponsors-profile), can use your kubeconfig and act as you: run agents as another user with an [agent profile](agents.md#isolated-an-agent-profile).

## Journal

A cluster session is recorded as a query log ([databases.md](databases.md#query-log)). Each request has a line of kind `request`. A watch, `kubectl logs -f` and a followed node log (`containerLogs`) also get a line of kind `stream_start` when they begin, so they show while they still run. That line has no query, status or counts. A request that the https front refuses has no line, nor has one of a session the gateway refuses as a whole (an AI agent, or [`in_cluster`](#modes) where the gateway may not use it).

| Key | Meaning |
| --- | --- |
| `command`, `method`, `host`, `path`, `query` | The request. The values of the query are masked. |
| `impersonated` | `user`, `uid` and `groups` it ran as. |
| `status`, `req_bytes`, `resp_bytes`, `duration_us` | The answer. `status` `403` with `decision` `allow` is the cluster's refusal. |
| `decision`, `error` | `decision` is `deny` when the gateway refused the request itself; `error` says what went wrong. `truncated`: the answer of the cluster broke off, or the client left or the session ended before the answer came. |
| `frames_out` | The events of a watch; not counted in a compressed answer. |
| `body` | The request body, only for JSON of at most 64 KiB. A larger body, YAML (server-side apply), protobuf and CBOR are left out. |

A line with `error` `truncated`, or with status `503`, does not say that the cluster did nothing: the request may have been carried out. Check the object, or the audit log of the cluster.

Answers are never written. In `body`, the values of keys that contain `password`, `secret`, `token` or `key` are masked (so `secretName` is too). The whole body is left out for a path with a `secrets` segment and for a body that holds a `Secret` or `SecretList`. The `kubectl.kubernetes.io/last-applied-configuration` annotation is dropped. A value that no key names as secret is kept: for example the `value` of an `env` entry of a pod, or the `value` of a JSON patch outside Secret paths. Treat the journal as sensitive.

The journal has the API requests only. What a workload does after a request created it is not in it.

## Refusals

| Answer | Cause |
| --- | --- |
| `400 werbot: upgrade is not supported for this path` | `exec`, `attach`, `cp`, `port-forward` or another upgrade. |
| `400 werbot: ambiguous request path` | A path two servers could read differently. |
| `400 werbot: this path of a node is not supported` | [Node proxy](#nodes). |
| `401 werbot: authentication required` | No token, or one that expired, was revoked or belongs to another organization or pool. Run `werbot kube login`. |
| `403 werbot: access denied` | No access, a token of another resource, a lock, an old second factor, a moderation rule, a PII filter that failed, a `server` address the [embedded gateway](configuration.md#embedded-gateway) may not reach, or a kubeconfig in a [secret store](vault.md) that the gateway cannot read. See below. |
| `403` with a Kubernetes status | An agent under a custom policy, the cluster's RBAC for `werbot:<login>` and the groups, or a group missing from `resourceNames`. |
| `open failed: … Resource <name> takes no open port …` | A stream to a cluster from `ssh -L`, or from a `werbot` older than this one. Use [`werbot connect`](connect.md#clusters) or `werbot kube login`. The `session.deny` reason is `local_token_required`. |
| `404 werbot: unknown application` | The host names no resource of the pool, or the gateway has not got it yet. |
| `502 werbot: response format <type> cannot be masked`, `502 werbot: response exceeds the output filter buffer`, `502 werbot: pii filter failed` | [PII rules](#pii-rules). |
| `503 werbot: gateway is not ready, try again later` | No server connection, or the gateway cannot read the resource (no kubeconfig credential): see its log. |
| `503 werbot: gateway is busy, try again later` | The session limit or the spool is full. |
| `503 … cannot use its own cluster identity`, `… is not running in a cluster` | [`in_cluster`](#modes). |
| `503 werbot: kubernetes API unavailable` | The gateway got no answer that it can pass on; the cluster may still have carried out the request ([Journal](#journal)). A suffix names the cause: `its certificate is not trusted`, `no answer in time`, `its answer broke off`, `the gateway cannot read its service account token`, or `the cluster refused the gateway's credential` (a `401` of the API server or of an aggregated one behind it). |

A refused connection of `werbot connect` can show as two `session.deny` events, one of them without a session kind.

For `403 werbot: access denied` the [audit log](audit-export.md) has a `session.deny` with its reason: `denied`, `target_not_allowed` for an address the embedded gateway may not reach, or `pii_filter_failed` for a PII filter that failed. A moderation refusal is a session that ended with `gate_denied`. An unreadable secret store is a session that ended with `error`; see the gateway log.

## PII rules

Under a PII output rule ([output filters](gateway.md#output-filters)) the gateway asks the cluster for JSON and masks each answer:

| Answer | Under the rule |
| --- | --- |
| JSON | Read whole, then masked. The answers a session holds at one time share 64 MiB. |
| A watch | Line by line. A line over 1 MiB ends the watch. |
| Pod logs, and node logs through `containerLogs` and `logs` | As text, as they come. `\u` escapes of JSON appear as their characters. A NUL byte ends the log. A `containerLogs` answer sent as HTML or XML is refused. |
| Other text: `/metrics`, a listing of node logs or an HTML or XML file among them, a page behind a `proxy` path | Read whole, then masked as text. |
| Protobuf, YAML, images and every other type | `502 werbot: response format <type> cannot be masked`. |

Not found: a value escaped twice (JSON inside a JSON string) or encoded in another way, and in text that is no log a value with `\u` escapes behind other text. Response headers are not filtered. One of them is `Warning`, which `kubectl` prints and whose text can come from an admission webhook.

A filter that fails ends the session.

## Nodes

Through `nodes/<name>/proxy` only `GET` and `HEAD` pass, and only for `metrics`, `stats`, `logs`, `containerLogs`, `pods`, `runningpods`, `healthz` and `configz`. Other paths of the kubelet can run commands, which Werbot could not record.

This rule covers the `nodes` of the cluster the resource names. It does not cover a kubelet reached through the `proxy` of a Service or a pod, or through the proxy of an aggregated API such as a member cluster. Give `services/proxy` and `pods/proxy` only where no kubelet can be reached that way, and do not give `nodes/proxy` in member clusters.

## Limits of this version

- No `kubectl exec`, `attach`, `cp` or `port-forward`. A command that creates something and then attaches to it (`kubectl run -i`, `kubectl debug -it`) may leave the object behind.
- `ssh -L` and `werbot connect --vnet` do not open a cluster ([werbot connect](#werbot-connect)).
- Sessions of AI agents are refused.
- The gateway does not check its own rights in the cluster; a missing rule shows up as a refused request.
