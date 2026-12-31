# Kubernetes clusters

A `kubernetes` resource puts a cluster behind a gateway. People run `kubectl` against `https://<slug>.<apps domain>`. The gateway checks access, signs in to the API server with its own credential, [impersonates](#rbac) the user and writes each request to the [journal](kubernetes-sessions.md#journal). The user does not get the gateway's credential.

It passes API requests, watches, followed logs, and `exec`, `attach`, `cp` and `port-forward`. [Commands, copies and the journal](kubernetes-sessions.md) says what is recorded and which rules hold. What was tried on a real cluster: [Tested and not verified](#tested-and-not-verified).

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

The gateway reaches the API server only through its own dialer. It ignores the proxy variables of its process, verifies the server certificate (there is no option to skip that) and does not follow redirects. The health probe asks `/version` without a credential, so any answer counts as healthy; the [resource check](#resource-check) then asks what the gateway may do. The modes `eks`, `gke` and `aks` are refused.

A proxy of your own in front of the API server must end the streams of a command, not only close the connection. Otherwise a command that succeeded is reported as `werbot: the stream of the cluster broke`.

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
| `Impersonate-Extra-werbot.io%2Fsession` | The Werbot session id; for a command, the id of its own session. |

What the user may do is decided by the cluster's RBAC for `werbot:<login>` and the groups. Kubernetes adds the group `system:authenticated` to every such user, so rights bound to it apply too.

Users need `create` on `pods/exec` and `pods/attach` on every cluster version, because the gateway always sends `POST`. Port-forward keeps the client's method, so it needs `get` or `create` on `pods/portforward`.

Werbot does not limit what the cluster's RBAC allows. A role that lets a user read Secrets, create service account tokens or approve certificate requests gives that user a credential that works without Werbot, past its rules and its journal. Do not bind such roles to people, and let only the gateway reach the API server where you can.

The gateway's own account needs only the right to impersonate:

| Rule | Constrained (Kubernetes 1.36 and later) | Legacy (below 1.36) |
| --- | --- | --- |
| `users` | `authentication.k8s.io`, verb `impersonate:user-info` | core group, verb `impersonate` |
| `groups`, limited by `resourceNames` | `authentication.k8s.io`, `impersonate:user-info` | core group, `impersonate` |
| `uids`, `userextras/werbot.io/session`, `userextras/werbot.io/approval` | `authentication.k8s.io`, `impersonate:user-info` | `authentication.k8s.io`, `impersonate` |
| What impersonated requests may do | `*/*`: `impersonate-on:user-info:<verb>` per allowed verb; non-resource URLs: `impersonate-on:user-info:get` | No such rule. |

The chart also grants `create` on `selfsubjectaccessreviews`, which the [resource check](#resource-check) uses. The `approval` extra is not used yet. On 1.36 the constrained role needs `create` among `impersonate-on:user-info:<verb>`, or `exec` is refused.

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

## Resource check

The gateway asks the API server what its own account may do, with `SelfSubjectAccessReview`. It checks a resource again 10 minutes after a good result, and in the next pass (about a minute) when the result was not ok or the resource or its credential changed. A check takes 30 seconds at most.

| Result | Meaning |
| --- | --- |
| `gateway cannot impersonate users (docs/kubernetes.md#rbac)`, `gateway cannot impersonate group <g>` | The resource is unhealthy. Add the missing rule, or the group to `resourceNames`. |
| `the cluster did not say what the gateway may do (docs/kubernetes.md#rbac)`, `werbot: kubernetes API unavailable …` | The check got no answer it can use. |
| `excess:*`, `excess:bind`, `excess:escalate`, `excess:nodes/proxy` | Warning: the account has rights it does not need. |
| `legacy_impersonation` | Warning: on 1.36 or later the old `impersonate` verb is still granted. |
| `legacy_token` | Warning: the kubeconfig holds a token that never expires. |
| `users_unconfirmed` | Warning: no right on every user. That is fine when the role lists each `werbot:<login>`. |
| `requests_unconfirmed` | Warning (constrained rules): the gateway may not act on every namespace. A role limited to namespaces shows it on purpose. |

Right after a gateway restart, a cluster without the rights shows healthy until its first check ends. With two probing instances, a successful one wins. The warnings and version of a cluster that no longer answers stay visible.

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
- When the installed release comes from a chart without these values, use `--reset-then-reuse-values` or a values file. With `--reuse-values` the new modes stay off, and `--set kubernetes.inCluster=true` fails with `kubernetes.rbac must be auto, constrained or legacy`.
- Point `*.<apps domain>` at the Service. Outside `ClusterIP` the chart sets `externalTrafficPolicy: Local`, so the pod sees the client address when the load balancer keeps it. The default load balancer of DigitalOcean does (Kubernetes 1.36.6); others are not verified by us.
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

| Event | New requests | Open watch, followed log, port-forward or command |
| --- | --- | --- |
| The session is terminated | `401`; run `werbot kube login` again (the cache may still hold the dead token) | Ends |
| One command is terminated | Not affected | Only that command ends |
| `werbot logout`, or the CLI session is revoked | `401` within 30 seconds | Goes on until another request with the same token is refused, or for one of the reasons below |
| A lock on the user, team, resource or CLI session | Refused; a locked CLI session gets no token | Ends |
| A binding or grant ends, the user leaves the organization, or a schedule or network rule stops it | Refused | Ends at the expiry, or with the next policy snapshot, within 60 seconds |
| The token expires | `kubectl` gets a new one | Goes on, as after a logout |
| No activity for the idle timeout (1 hour unless the resource sets one) | A new session | Ends: a quiet watch brings nothing |
| The session reaches its maximum duration | A new session | Ends |
| The groups or the cluster address change | A new session | Ends |
| The server is unreachable | Pass for up to 30 seconds in an open session, then `503`; a new session, token or command is refused at once | Goes on, except under [`lock_mode` `strict`](gateway.md#lock-mode-and-clock) |
| The gateway shuts down | Refused | Ends after the [drain timeout](gateway.md#readiness-shutdown-and-limits) |

Terminating ends the session of one gateway instance; the token stops working on the others within 30 seconds, but a watch open there goes on like after a logout. The user can run `werbot kube login` again: to keep someone out, use a [lock](jit.md#locks).

A replaced kubeconfig credential serves the next session; a running one keeps the old.

A rule that asks for a fresh second factor applies when a session opens. The front cannot ask: the request gets `403`, and `werbot kube login` lets you step up. Command, class and path rules and command approvals do not apply to API requests; they hold for [`kubectl exec`](kubernetes-sessions.md#rules-and-approvals). Custom Cedar policies see `context.kind` `http` (or `stream`), and `exec` or `terminal` for a command. A cluster under a moderation rule is refused. Under a PII output rule its answers are masked ([PII rules](kubernetes-sessions.md#pii-rules)).

AI agents cannot use clusters: no token is issued to them, and the gateway answers their requests with `403`, whatever the policy says. Where a custom policy lets an agent's session open, the refused session holds a slot until it idles out and writes no journal line. This holds for sessions of an agent. A program that runs as your OS user, such as an agent in the [shared profile mode](agents.md#shared-the-sponsors-profile), can use your kubeconfig and act as you: run agents as another user with an [agent profile](agents.md#isolated-an-agent-profile).

## Refusals

| Answer | Cause |
| --- | --- |
| `400 werbot: upgrade is not supported for this path` | An upgrade other than `exec`, `attach` or `port-forward` of a pod, one through a `proxy` path included. |
| `400 werbot: ambiguous request path` | A path two servers could read differently. |
| `400 werbot: this path of a node is not supported` | [Node proxy](#nodes). |
| `401 werbot: authentication required` | No token, or one that expired, was revoked or belongs to another organization or pool. Run `werbot kube login`. |
| `403 werbot: access denied` | No access, a token of another resource, a lock, an old second factor, a moderation rule, a PII filter that failed, a `server` address the [embedded gateway](configuration.md#embedded-gateway) may not reach, or a kubeconfig in a [secret store](vault.md) that the gateway cannot read. See below. |
| `403 werbot: you have too many open sessions on this gateway, close some and try again` | You are at the [limit of sessions of one user](gateway.md#readiness-shutdown-and-limits). |
| `403` with a Kubernetes status | An agent under a custom policy, the cluster's RBAC for `werbot:<login>` and the groups, or a group missing from `resourceNames`. |
| `open failed: … Resource <name> takes no open port …` | A stream to a cluster from `ssh -L`, or from a `werbot` older than this one. Use [`werbot connect`](connect.md#clusters) or `werbot kube login`. The `session.deny` reason is `local_token_required`. |
| `404 werbot: unknown application` | The host names no resource of the pool, or the gateway has not got it yet. |
| `502 werbot: response format <type> cannot be masked`, `502 werbot: response exceeds the output filter buffer`, `502 werbot: pii filter failed` | [PII rules](kubernetes-sessions.md#pii-rules). |
| `503 werbot: gateway is not ready, try again later` | No server connection, or the gateway cannot read the resource (no kubeconfig credential): see its log. |
| `503 werbot: gateway is busy, try again later` | The session limit or the spool is full. |
| `503 … cannot use its own cluster identity`, `… is not running in a cluster` | [`in_cluster`](#modes). |
| `503 werbot: kubernetes API unavailable` | The gateway got no answer that it can pass on; the cluster may still have carried out the request ([Journal](kubernetes-sessions.md#journal)). A suffix names the cause: `its certificate is not trusted`, `no answer in time`, `its answer broke off`, `the gateway cannot read its service account token`, or `the cluster refused the gateway's credential` (a `401` of the API server or of an aggregated one behind it). |

A token of another resource, a live one of another cluster included, gets `403`. A redirect from the cluster reaches the client as it is, without a credential; the gateway does not follow it. Refusals of `exec`, `cp` and port-forward: [commands](kubernetes-sessions.md#refusals).

A refused connection of `werbot connect` can show as two `session.deny` events, one of them without a session kind.

For `403 werbot: access denied` the [audit log](audit-export.md) has a `session.deny` with its reason: `denied`, `target_not_allowed` for an address the embedded gateway may not reach, or `pii_filter_failed` for a PII filter that failed. A moderation refusal is a session that ended with `gate_denied`. An unreadable secret store is a session that ended with `error`; see the gateway log.

## Nodes

Through `nodes/<name>/proxy` only `GET` and `HEAD` pass, and only for `metrics`, `stats`, `logs`, `containerLogs`, `pods`, `runningpods`, `healthz` and `configz`. Other paths of the kubelet can run commands, which Werbot could not record.

This rule covers the `nodes` of the cluster the resource names. It does not cover a kubelet reached through the `proxy` of a Service or a pod, or through the proxy of an aggregated API such as a member cluster. Give `services/proxy` and `pods/proxy` only where no kubelet can be reached that way, and do not give `nodes/proxy` in member clusters.

## Tested and not verified

Tested on kind clusters with Kubernetes 1.35.8 and 1.36.4 (containerd), with `kubectl` 1.30.14, 1.31.14, 1.32.13, 1.33.13, 1.34.13, 1.35.12, 1.36.8 and 1.37.4, over WebSocket and SPDY:

- through the https front with all of them, and through `werbot connect` with 1.30.14 and 1.37.4: `get`, `get -w`, `logs -f`, `exec` (with input, exit codes), `cp` of many files both ways, port-forward;
- command rules and approvals, a copy refused by a rule, and terminal rules (with the client library of `kubectl`, which also stood in for an interactive terminal), through the https front;
- copy hashes (also with `--retries`), masking of `exec`, `logs` and API answers with a test filter, terminate and revoke;
- the RBAC of the chart in both variants, `helm upgrade`, and the audit log of the cluster.

`exec` and `cp` use WebSocket in all eight versions; port-forward uses SPDY in 1.30 and WebSocket from 1.31 (`KUBECTL_REMOTE_COMMAND_WEBSOCKETS=false` and `KUBECTL_PORT_FORWARD_WEBSOCKETS=false` select SPDY).

`kubectl get pods` shows only `Error from server (Forbidden): unknown` when the API server refuses the impersonation during discovery; `kubectl get --raw /api` shows the reason. After a change of the ClusterRole the API server kept its old decision for about 10 seconds.

Also tested on one managed cluster, DigitalOcean with Kubernetes 1.36.6, with a wildcard certificate of Let's Encrypt and public DNS. Through a gateway outside the cluster:

- the same `kubectl` versions over WebSocket and SPDY, with copies, port-forward, command rules, masking, terminate and revoke, and the RBAC of the chart;
- k9s 0.60.0, through the https front and through `werbot connect`: list, log and a shell in a pod;
- Lens 2026.12 on macOS, also through both: list, log, a terminal in a pod and port forwarding.

With the chart in the cluster, behind its load balancer: installation, sign-in, `get`, `logs`, `exec`, `cp` and port-forward with `kubectl` 1.36.8, k9s, the client address in the session, a restart of the pod without a new token, and `helm upgrade`.

Not verified by us: the clusters of other clouds, CRI-O, the audit log of a managed cluster, `kubectl` and `werbot kube` on Windows, and the Enterprise PII module.

## Limits of this version

- A command that creates something and then attaches to it (`kubectl run -i`, `kubectl debug -it`) can leave the object behind.
- `ssh -L` and `werbot connect --vnet` do not open a cluster ([werbot connect](#werbot-connect)).
- Sessions of AI agents are refused.
- There is no quota of commands for a person: one user can take the whole [limit of a gateway](scaling.md#resources), also with commands that wait for an approval. The gateway's log names who it is.
