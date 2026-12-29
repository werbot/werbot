# Elasticsearch

A resource of type `elasticsearch` lets a user reach Elasticsearch over HTTP through a gateway. `werbot connect` opens a local HTTP port; the gateway checks every request with the policy for `elasticsearch.query`, adds the credential of the session and proxies the request to the database. The client never sees the credential and cannot bring its own. Approvals, the query log and the agent credential work as for the SQL types in [databases.md](databases.md); this page lists what is specific to Elasticsearch.

## Resource fields

| Field | Meaning |
| --- | --- |
| `url` | `http://host[:port]` or `https://host[:port]`, up to 2048 bytes: no user name, query or fragment, and a path that is empty or `/`. Without a port: `9200`. |
| `ca_pem` | PEM CA certificates that verify an `https` server, up to 65 536 bytes. Empty uses the system roots. It is ignored for an `http` url. |
| `secret_tables` | Up to 64 globs (`path.Match` syntax, each up to 255 characters) over index names. A request that reads a matching index gets the class `secrets`. So does a request with very many or very long names, as for [databases](databases.md#requests-with-very-many-names). |
| `username` | Elasticsearch user the gateway logs in as, up to 256 bytes. Required for a `password` credential. |
| `agent_username` | Elasticsearch user AI agents log in as with a `password` credential, with the [agent credential](#agent-credential). An API key names its own user. Empty: agents with a password get no access. |

Credentials: `password` (HTTP Basic with `username`) or `api_key` (`Authorization: ApiKey <key>`). The API key is the `encoded` value of the Elasticsearch create API key reply, 1 to 4096 printable characters without spaces. With no credential no `Authorization` is sent and the database decides. The credential is never written to errors, logs, audit data or the query log. The health probe is a TCP connect.

### TLS to the database

An `https` url is verified like `verify-full`: the chain and the host name, against `ca_pem` or the system roots. There is no `disable` or `verify-ca` choice. An `http` url sends requests, replies and the credential in plain text: use it only on a network you trust, and run the gateway next to the database.

## Connect

```sh
werbot connect --gateway gw.example.com --login alice search
curl http://127.0.0.1:9200/_cat/indices
```

`werbot connect` ([connect.md](connect.md)) opens a local HTTP port for the resource; it is plain HTTP, TLS to the database is the gateway's. Clients work when they send no credential (`curl` and `go-elasticsearch` are tested). The gateway removes `Authorization`, `Proxy-Authorization`, `es-security-runas-user`, `es-secondary-authorization`, `Idempotency-Key` and `X-Idempotency-Key` from every request and sends the credential of the session only. Replies that the gateway writes itself carry `X-Elastic-Product: Elasticsearch` (so clients that check the product accept them) and `X-Werbot-Response: 1`; a header with that name from the database is removed.

The local port is guarded against web pages: a request with an `Origin`, `Sec-Fetch-Site` or `Sec-Fetch-Mode` header is answered 403 `werbot: browser requests are not allowed`, and a request whose `Host` is not `localhost`, an IP address or a name under `.werbot` is answered 403 `werbot: host <name> is not allowed`. The names of `werbot connect --vnet` ([vnet.md](vnet.md)) are accepted. `Upgrade` and `CONNECT` are refused with 400 `werbot: protocol upgrade is not allowed`.

If the database cannot be reached, or the session cannot start (for example a resource without `agent_username` in an agent session), the client gets 502 `werbot: connection to <resource> failed`; for a session that cannot start the answer carries `Connection: close` and the session ends.

## Query checks

Every request is decided by the policy for `elasticsearch.query`. The text is `METHOD /path?query`, a newline and the body, as the database gets it (the path as the client sent it, escapes kept; the classifier decodes it segment by segment). The request carries `classes` and, in the Cedar context, `tables` (index names) and `write_tables`. [Command rules](policies.md#command-rules) apply with the same classes.

| Class | Requests |
| --- | --- |
| `read` | `_search`, `_count`, `_mget`, `_msearch`, `_query` (ES\|QL), `_sql`, `_field_caps`, `_explain`, `_pit`, `_async_search` and other search APIs with `GET`, `POST` or `DELETE`; any other `GET` or `HEAD`. |
| `write` | `PUT`, `POST` or `DELETE` of `_doc`, `_create`, `_update`, `_bulk`, `_update_by_query`, `_mapping`, `_settings`, `_aliases`, `_refresh`, `_flush`, `_forcemerge`, …; `POST _reindex`; `PUT` of an index. |
| `destructive` | `DELETE` of an index, `_delete_by_query`, and `_aliases` with `remove_index`. |
| `privilege` | `_security`, `_snapshot` and `_ilm` (any method), `_cluster`, `_nodes` and `_scripts` with a method other than `GET`, `POST _tasks/…/_cancel`. |
| `secrets` | A read of an index that matches `secret_tables`. |
| `opaque` | Requests the classifier cannot judge (see below). |

A request that acts on several indices takes the union of the classes. The tables are the index names of the path and of the body: `_msearch` headers, `_mget` documents, `_reindex` source and destination, `_aliases` actions, terms lookups and similar references (`index`, `_index`, `indices`, `target_index` at any depth). For `_bulk` every action is read; the source of an `index` or `create` action is not (it is shown as `{}` in the text), the body of an `update` is.

### Indices, aliases and secret tables

- **Aliases are not resolved.** The classifier sees the name in the request. An alias that points to a secret index is not a secret: put the alias in `secret_tables` too, or deny the aliases with a rule.
- A name that is not one concrete local index (a wildcard, a list with a wildcard, `_all`, date math `<…>`, an exclusion `-name`, a remote `cluster:index`) counts as `*`, all indices. So does a read that names no index and returns documents (`/_search`, `/_query`, `/_sql`, …). While `secret_tables` is set, `*` counts as secret: such a request is `secrets`. Metadata reads without an index (`_cat/indices`, `_cluster/health`, `_nodes`, the root) name no table.

### Limits of the classifier

The result is `opaque` for: a script anywhere in a body (a `script` key or a key ending in `_script`); `?source=` in the query; a body that is not JSON or NDJSON (`application/json`, `application/x-ndjson` and the `vnd.elasticsearch+` forms), more than one `Content-Type`, or a body with a `Content-Encoding` (a compressed or encoded body cannot be read); the same key twice in one object at any depth; invalid UTF-8; a body that is not the JSON the API takes (`docs`, `ids`, `actions` that are not arrays); a path segment that is empty, `.`, `..` or decodes to `/`; search templates (`/_search/template`, `_msearch/template`, `_render/template`); an unknown method or API that is not a plain `GET`; and a text over 1 MiB. **A blank line inside or after a `_bulk` body is `opaque`** too (it stays safe: Elasticsearch may ignore blank lines, the classifier does not guess). An unreadable body gives a bare `[opaque]` without path class or tables.

`opaque` is a class of its own: a rule on `write` or `destructive` does not match it. List `opaque` in the rule to cover it. Agents are refused `opaque`.

The bodies of `_security` requests (and of a path the classifier cannot read) are shown compactly with every `password` and `password_hash` value as `[masked]` in the query log and in approvals. A request whose body the gateway cannot read (a body that is not JSON or NDJSON, or one with a `Content-Encoding`), or a `_security` body that is masked whole, is never approved: a rule that asks for an approval denies it with `not allowed (<classes>)`. A `_security` body masked whole keeps the classes of its path (`privilege`) next to `opaque`.

## Denials and approvals

A denied request gets 403 with the body of an Elasticsearch `security_exception`: `werbot: query denied: <message>` (the rule's message, or `not allowed (<classes>)`). The connection goes on. A request body is at most 48 MiB (`413 werbot: request body exceeds 50331648 bytes`).

A request under an `approval` rule is answered 403 at once with `werbot: approval required <id>: <url>; rerun after approval`: an HTTP client cannot wait. Send the same request again once it is approved. The rerun is decided again and reuses the approval for 10 minutes (same user or agent run, resource, database and text). The approval holds the text of the request. **The sources of `index` and `create` actions of `_bulk` are not part of it**: it covers the actions and the target indices, not the content. A text over 16 384 bytes is refused.

## Limits

- The gateway buffers a request body (at most 48 MiB); replies stream.
- The HTTP server of the session has no read deadline on the stream, so a slow client holds its session until the session idle timeout.
- A person's reply is not changed. With masked output (`mask_output`, [policies.md](policies.md#output-masking)) the gateway reads the whole reply to mask it, asks the database for an uncompressed reply, and refuses an encoded one with 502. Such a reply is at most 48 MiB: past it the client gets `werbot: result exceeds 50331648 bytes`. This differs from PostgreSQL and MySQL, which mask per row.

## Agent credential

AI agents reach Elasticsearch only with a second credential (slot `agent_readonly`): a `password` for the user `agent_username`, or an `api_key`. Create a role that can only read, then an API key or a user with it:

```
POST /_security/role/werbot_agent
{ "indices": [{ "names": ["*"], "privileges": ["read"] }] }

POST /_security/api_key
{ "name": "werbot-agent", "role_descriptors": { "read": { "indices": [{ "names": ["*"], "privileges": ["read"] }] } } }
```

The check calls `GET /_security/_authenticate` as the agent. For an API key it reads the key's own role descriptors (without any, the owner's privileges); for a user it reads the user's privileges. Allowed are the index privileges `read`, `view_index_metadata`, `monitor` and `read_cross_cluster`, and the cluster privilege `monitor`. Any other index or cluster privilege, `run_as`, global and remote cluster privileges are findings: the status is `has_write` with the first five. A failed call is `error`. Application privileges are not checked. Statuses and the refusal of agents unless the status is `ok` are as in [databases.md](databases.md#agent-credential).

An agent session sends the agent credential. The agent baseline allows `read`; the rest is denied unless a rule allows it or asks for an approval. An approved write runs with the primary credential of `username` (the credential of the approval, for exactly that text). Agent limits ([agents.md](agents.md#limits)): `max_queries` and `max_result_bytes` apply: a reply with a known length over the limit is answered 403 `werbot: result exceeds <n> bytes`, a chunked reply is cut at the limit. With masked output a reply past the limit is refused whole with the same 403, never cut. `max_rows` and `statement_timeout` are not applied by the gateway for Elasticsearch ([agents.md](agents.md#redis-mongodb-and-elasticsearch-databases)).

## Query log

An `elasticsearch` session is recorded as a query log as in [databases.md](databases.md#query-log). A line has `kind` `request`, the text (cut to 4096 bytes with `…`), `bytes` of the reply and, for a refusal, `error` such as `http 403`. The refusals of the local port (browser headers, a foreign `Host`, `Upgrade` and `CONNECT`, a body over the limit) are lines with decision `deny`, the refusal as `error` and no text.
