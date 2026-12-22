# Data of an organization

Every organization has a data key of its own. Werbot encrypts the secrets of the organization with it, so a value of one organization does not open with the key of another.

## Keys

The data key is 32 random bytes. Werbot makes it when it first encrypts something for the organization and stores it in the table `org_key`, encrypted with the installation key `WERBOT_SECRET_KEY` ([configuration.md](configuration.md#secret-key)). The key does not change afterwards. All encryption is AES-256-GCM.

| Encrypted with | What |
| --- | --- |
| The key of the organization | Resource credentials, logins to secret stores, tokens for MCP servers, client secrets of identity providers and the refresh tokens they issue, SSH and workload CA keys, host keys of gateway pools, secrets of audit sinks, the LLM API key, secrets in the settings of Enterprise modules |
| The installation key | TOTP secrets of people, the CA key of the gateway tunnel, the signing key of recordings, the OAuth signing key, queued emails, the state of a login or connection in progress, and the data keys themselves |

Each stored secret has the id of its key beside it: eight hex digits for an installation key, `org:` and eight hex digits for the key of an organization. Werbot reads both. The id is a part of the SHA-256 of the key and does not reveal it.

### Backup

The database holds the only copy of the data keys, and `WERBOT_SECRET_KEY` is needed to read them. A backup needs both, kept apart ([upgrading.md](upgrading.md#backup)). A lost row of `org_key` cannot be made again: everything encrypted with that key is lost, and an export of single tables without `org_key` cannot be read.

With asynchronous replication a failover can lose a key as well. If the first key of an organization is stored just before the primary fails, the standby may not have it. A server forgets its keys when its connection to the primary closes. When the host vanishes without closing the connection, the server notices after up to about 150 seconds, and until then it goes on encrypting with the key it remembers. Values encrypted in that time cannot be read later: enter these secrets again. Synchronous replication prevents this.

### Restore a lost key

When rows of `org_key` were lost and the rest of the database is intact:

1. Stop every server. A running one keeps keys in memory, and it makes a new key for an organization that has none as soon as it encrypts something. The log line `organization key created` with the organization and the key id shows when that happened.
2. Look for the row of the organization in `org_key`. If there is one, a new key was made after the loss. Do not overwrite or delete it: values encrypted since then need it, and the older ones need the lost row. Keep a copy of both rows and ask for help.
3. If there is no row, insert the one from the backup, with `org_id`, `wrapped`, `wrap_key_id` and `created_at` unchanged. The installation key it was wrapped with must be in `WERBOT_SECRET_KEY` or `WERBOT_SECRET_KEY_PREVIOUS`.
4. Start the servers.

### When a key cannot be read

Werbot never falls back to plain text or to another key. The operation that needs the secret fails and the stored value stays as it is:

- `orgkey: organization key not found`: the organization has no row in `org_key` ([restore it](#restore-a-lost-key)).
- `secretbox: unknown key id`: the value, or the data key itself, was encrypted with a key this server does not have. After a change of `WERBOT_SECRET_KEY` the previous key belongs in `WERBOT_SECRET_KEY_PREVIOUS`.
- `orgkey: stored key belongs to another organization`: a row of `org_key` was copied from another organization. Werbot encrypts nothing with such a row, so it is the one case where a row may be replaced: stop the servers and put the original back from a backup.
- `context deadline exceeded` or `canceling statement due to statement timeout`: PostgreSQL did not answer. A key that a replica has not read yet is waited for up to 5 seconds.

A replica keeps the keys it has used in memory, so secrets of these organizations open without a query. It reads the others over two PostgreSQL connections of its own ([scaling.md](scaling.md#postgresql)).
