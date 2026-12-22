# Data of an organization

Every organization has a data key of its own. Werbot encrypts the secrets of the organization with it, so a value of one organization does not open with the key of another.

## Keys

The data key is 32 random bytes. Werbot makes it when it first encrypts something for the organization and stores it in the table `org_key`, encrypted with the installation key `WERBOT_SECRET_KEY` ([configuration.md](configuration.md#secret-key)). The key does not change afterwards. All encryption is AES-256-GCM.

| Encrypted with | What |
| --- | --- |
| The key of the organization | Resource credentials, logins to secret stores, tokens for MCP servers, client secrets of identity providers and the refresh tokens they issue, SSH and workload CA keys, host keys of gateway pools, secrets of audit sinks, the LLM API key, secrets in the settings of Enterprise modules |
| The installation key | TOTP secrets of people, the CA key of the gateway tunnel, the signing key of recordings, the OAuth signing key, queued emails, the state of a login or connection in progress, and the data keys themselves |

Each stored secret has the id of its key beside it: eight hex digits for an installation key, `org:` and eight hex digits for the key of an organization. Werbot reads both, and encrypts every new secret of an organization with the key of the organization. The id is a part of the SHA-256 of the key and does not reveal it.

### Secrets of version 1.2 and older

Version 1.2 and older encrypted every secret with the installation key. The first start of a newer server moves the secrets of all organizations to their own keys, without a command. The upgrade needs a stop of every server ([upgrading.md](upgrading.md#12--13-ssh-relay-gateway-versions-and-packages)); the move itself runs afterwards, while the server works normally. Each organization is a job `orglife.reseal`. The job opens a value, encrypts it with the key of the organization, opens the new value with the stored key and compares the two texts. Only then does it replace the old value. It works in batches of 500 and takes about a second for 10,000 values in our test. A stopped job goes on with what is left.

The values in the second row of the table above are not moved and keep the installation key: TOTP secrets, the CA key of the gateway tunnel, the signing key of recordings, the OAuth signing key, queued emails and the state of a login or connection in progress. They belong to a person or to the installation, or name their organization only once they are opened.

The state is in the database:

```sql
SELECT resealed_key_id FROM installation;
```

It holds the id of the current installation key when a look found no secret of an organization under an installation key and no data key under a previous one, and is empty while something is left. It stays empty for good while there is a value that cannot be moved. The server log says `moving stored secrets to the keys of their organizations` with the number of organizations, `secrets moved to the key of the organization` for each of them, and `stored secrets of all organizations are sealed with their own keys` at the end. The last line and the state come with the next look, a minute or more after the jobs.

Every server looks again: while something is left after one minute and then less often, up to one hour; every hour when nothing is left, and once a day after a day without a finding. So the secrets that an old server still writes are moved too.

A value that cannot be moved stays exactly as it is. The log names the organization, and for single values the table, the column and the number, at each start and then once a day:

- `stored secrets cannot be opened and stay as they are`: the values were encrypted with a key this server does not have, or are damaged. If the key still exists, add it to `WERBOT_SECRET_KEY_PREVIOUS` and restart. If not, enter these secrets again.
- `secrets of an organization cannot be moved to its key`: the data key of the organization cannot be used ([When a key cannot be read](#when-a-key-cannot-be-read)), its rows were in use at every try, or the data key is not in the database that holds the values, as can happen during a failover (`the new value does not open to the old text`). Nothing is replaced then. The other organizations are moved.

### Change the installation key

After a change of `WERBOT_SECRET_KEY` ([configuration.md](configuration.md#secret-key)) the same job encrypts the data keys with the new key. The secrets of the organizations do not change, and no longer need the previous key once `resealed_key_id` has the id of the new one. The id is the first eight hex digits of the SHA-256 of the decoded key:

```sh
printf %s "$WERBOT_SECRET_KEY" | base64 -d | sha256sum | cut -c1-8
```

The values of the installation are not encrypted again. They need the previous key for as long as they exist: TOTP secrets, the CA key of the gateway tunnel, the signing key of recordings, the OAuth signing key and emails that were in the queue. Keep the previous key in `WERBOT_SECRET_KEY_PREVIOUS`. Without it the server does not start.

The simple way is to stop every server, change the key and start them again. Several replicas can change it without a common stop, in two steps:

1. Add the new key to `WERBOT_SECRET_KEY_PREVIOUS` on every replica and restart them one after another. `WERBOT_SECRET_KEY` stays the old key.
2. When every replica runs with both keys, set the new key as `WERBOT_SECRET_KEY` and the old one in `WERBOT_SECRET_KEY_PREVIOUS`, and restart them one after another again.

Every replica then has both keys at any time and reads everything the others write.

Do not skip the first step. The first server with the new key encrypts all data keys with it within seconds, and a replica that has only the old key can no longer read them. It goes on with the data keys it has in memory. For every other organization its sessions, logins and exports fail with `secretbox: unknown key id` until it gets the new key and is restarted. Nothing is lost and no data key is replaced. Up to version 1.2 only values written after the change were affected.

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

Werbot never falls back to plain text or to another key. The operation that needs the secret fails and the stored value stays as it is.

For resource credentials, secret stores, MCP tokens and workload certificates the user reads `the secret cannot be decrypted` or `the secret cannot be encrypted`. While PostgreSQL does not answer, the text is `the encryption key of the organization cannot be read now, try again`. While the host key of one gateway pool cannot be read, `werbot connect`, `ssh`, `ls` and the MCP tools answer `the key of a gateway cannot be read` for the whole organization, so that no client drops a key it has pinned. The log line `gateway host key cannot be opened` names the pool, once an hour. When a data key is lost or cannot be read, restore the key first ([Restore a lost key](#restore-a-lost-key)); enter secrets again only when it is lost for good, because a new secret makes a new key and the old one can then no longer be put back. An audit sink whose secret is lost for good can be disabled or deleted, and works again when you enter its whole secret; the events it missed are then delivered, except those that the audit retention deleted meanwhile ([audit-export.md](audit-export.md)).

The server log names the organization and the cause:

- `orgkey: organization key not found`: the organization has no row in `org_key` ([restore it](#restore-a-lost-key)).
- `secretbox: unknown key id`: the value, or the data key itself, was encrypted with a key this server does not have. After a change of `WERBOT_SECRET_KEY` the previous key belongs in `WERBOT_SECRET_KEY_PREVIOUS`.
- `orgkey: stored key belongs to another organization`: a row of `org_key` was copied from another organization. Werbot encrypts nothing with such a row, so it is the one case where a row may be replaced: stop the servers and put the original back from a backup.
- `context deadline exceeded` or `canceling statement due to statement timeout`: PostgreSQL did not answer. A key that a replica has not read yet is waited for up to 5 seconds.

A replica keeps the keys it has used in memory, so secrets of these organizations open without a query. It reads the others over two PostgreSQL connections of its own ([scaling.md](scaling.md#postgresql)).
