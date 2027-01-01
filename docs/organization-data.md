# Data of an organization

Every organization has a data key of its own. Werbot encrypts the secrets and the session recordings of the organization with it, so a value of one organization does not open with the key of another. [Deleting the organization](#delete-the-organization) destroys that key in the database; earlier backups of the database [still have it](#what-stays).

## Keys

The data key is 32 random bytes. Werbot makes it when it first encrypts something for the organization and stores it in the table `org_key`, encrypted with the installation key `WERBOT_SECRET_KEY` ([configuration.md](configuration.md#secret-key)). The key does not change afterwards. All encryption is AES-256-GCM.

| Encrypted with | What |
| --- | --- |
| The key of the organization | Resource credentials, logins to secret stores, tokens for MCP servers, client secrets of identity providers and the refresh tokens they issue, SSH and workload CA keys, host keys of gateway pools, secrets of audit sinks, the LLM API key, secrets in the settings of Enterprise modules, the secret access key of the [own recording bucket](#own-recording-bucket), [session recordings](#session-recordings), [exports](#export) |
| The installation key | TOTP secrets of people, the CA key of the gateway tunnel, the signing key of recordings, the OAuth signing key, queued emails, the state of a login or connection in progress, and the data keys themselves |

Each stored secret has the id of its key beside it: eight hex digits for an installation key, `org:` and eight hex digits for the key of an organization. Werbot reads both, and encrypts every new secret of an organization with the key of the organization. The id is a part of the SHA-256 of the key and does not reveal it.

### Secrets of version 1.2 and older

Version 1.2 and older encrypted every secret with the installation key. The first start of a newer server moves the secrets of all organizations to their own keys, without a command. The upgrade needs a stop of every server ([upgrading.md](upgrading.md#12--13-ssh-relay-gateway-versions-and-packages)); the move itself runs afterwards, while the server works normally. Each organization is a job `orglife.reseal`. The job opens a value, encrypts it with the key of the organization, opens the new value with the stored key and compares the two texts. Only then does it replace the old value. It works in batches of 500 and takes about a second for 10,000 values in our test. A stopped job goes on with what is left.

The values in the second row of the table above are not moved and keep the installation key: TOTP secrets, the CA key of the gateway tunnel, the signing key of recordings, the OAuth signing key, queued emails and the state of a login or connection in progress. They belong to a person or to the installation, or name their organization only once they are opened.

The state is in the database:

```sql
SELECT resealed_key_id FROM installation;
```

It holds the id of the current installation key when a look found no secret of an organization under an installation key and no data key under a previous one, and is empty while something is left. It stays empty for good while there is a value that cannot be moved. It does not prove that every value opens: a value under a lost key is reported when something reads it. The server log says `moving stored secrets to the keys of their organizations` with the number of organizations, `secrets moved to the key of the organization` for each of them, and `stored secrets of all organizations are sealed with their own keys` at the end. The last line and the state come with the next look, a minute or more after the jobs.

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

The database holds the only copy of the data keys, and `WERBOT_SECRET_KEY` is needed to read them. A backup needs both, kept apart ([upgrading.md](upgrading.md#backup)). Encrypted session recordings cannot be read without them either. A lost row of `org_key` cannot be made again: everything encrypted with that key is lost, and an export of single tables without `org_key` cannot be read.

With asynchronous replication a failover can lose a key as well. If the first key of an organization is stored just before the primary fails, the standby may not have it. A server forgets its keys when its connection to the primary closes. When the host vanishes without closing the connection, the server notices after up to about 30 seconds, and until then it goes on encrypting with the key it remembers. Values encrypted in that time cannot be read later: enter these secrets again. Synchronous replication prevents this.

### Restore a lost key

Without its row an organization can read neither its secrets nor its encrypted recordings, and a ready [export](#export) cannot be downloaded, while its 7 days go on. When rows of `org_key` were lost and the rest of the database is intact:

1. Stop every server. A running one keeps keys in memory, and it makes a new key for an organization that has none as soon as it encrypts something. The log line `organization key created` with the organization and the key id shows when that happened.
2. Look for the row of the organization in `org_key`. If there is one, a new key was made after the loss. Do not overwrite or delete it: values encrypted since then need it, and the older ones need the lost row. Keep a copy of both rows and ask for help.
3. If there is no row, insert the one from the backup, with `org_id`, `wrapped`, `wrap_key_id` and `created_at` unchanged. The installation key it was wrapped with must be in `WERBOT_SECRET_KEY` or `WERBOT_SECRET_KEY_PREVIOUS`.
4. Start the servers.

### When a key cannot be read

Werbot never falls back to plain text or to another key. The operation that needs the secret fails and the stored value stays as it is.

For resource credentials, secret stores, MCP tokens and workload certificates the user reads `the secret cannot be decrypted` or `the secret cannot be encrypted`. While PostgreSQL does not answer, the text is `the encryption key of the organization cannot be read now, try again`. While the host key of one gateway pool cannot be read, `werbot connect`, `ssh`, `ls` and the MCP tools answer `the key of a gateway cannot be read` for the whole organization, so that no client drops a key it has pinned. The log line `gateway host key cannot be opened` names the pool, once an hour. When a data key is lost or cannot be read, restore the key first ([Restore a lost key](#restore-a-lost-key)); enter secrets again only when it is lost for good, because a new secret makes a new key and the old one can then no longer be put back. Session recordings need the key too: replay and verification answer `the encryption key of the organization cannot be read; ask the operator`, and new chunks wait in the gateway spool ([failure-modes.md](failure-modes.md#failure-matrix)). A ready export needs it as well: while the key cannot be read it cannot be downloaded, and a new export fails with `key_lost` when the key is lost ([Export](#limits-and-failures)). An audit sink whose secret is lost for good can be disabled or deleted, and works again when you enter its whole secret; the events it missed are then delivered, except those that the audit retention deleted meanwhile ([audit-export.md](audit-export.md)).

The server log names the organization and the cause:

- `orgkey: organization key not found`: the organization has no row in `org_key` ([restore it](#restore-a-lost-key)).
- `secretbox: unknown key id`: the value, or the data key itself, was encrypted with a key this server does not have. After a change of `WERBOT_SECRET_KEY` the previous key belongs in `WERBOT_SECRET_KEY_PREVIOUS`.
- `orgkey: stored key belongs to another organization`: a row of `org_key` was copied from another organization. Werbot encrypts nothing with such a row, so it is the one case where a row may be replaced: stop the servers and put the original back from a backup.
- `context deadline exceeded` or `canceling statement due to statement timeout`: PostgreSQL did not answer. A key that a replica has not read yet is waited for up to 5 seconds.

A replica keeps the keys it has used in memory, so secrets of these organizations open without a query. It reads the others over two PostgreSQL connections of its own ([scaling.md](scaling.md#postgresql)).

## Session recordings

Werbot encrypts every chunk of a recording before it stores it, with AES-256-GCM and a key that is derived from the data key of the organization for that recording. The stored object is bound to its organization, its recording and its number, so a chunk copied to the place of another one does not open.

A file taken straight from the bucket or the disk is therefore not readable. A chunk object keeps the name `00000000.gz` but is not a gzip file. Read recordings through Werbot: the player on the session page, or `GET /api/recordings/<session_id>.cast` and `.querylog`. The `manifest.json` of a recording is not encrypted: it holds the session id, the number of chunks, their size before encryption, the final hash of the chain and the signature. The hash chain and the signature are over the data before encryption, so verification works as before.

Recordings that version 1.2 or older made, or began, stay unencrypted at their old place and are read as before.

| Recording | Object keys |
| --- | --- |
| In the storage of the installation | `orgs/<organization id>/<session id>/…` |
| In the own bucket of the organization | `<prefix><organization id>/<session id>/…` |
| Made or begun by 1.2 or older | `<organization id>/<session id>/…` |

On the file system these are paths under `WERBOT_DATA_DIR/recordings`.

## Own recording bucket

An owner can have the recordings of the organization stored in an S3-compatible bucket of its own, under **Organization → Organization data**. Where the installation uses plans, the plan must include it ([usage.md](usage.md#own-recording-bucket)). Saving and removing the bucket ask for the second factor again and are audited as `org_storage.set` and `org_storage.delete`.

| Setting | Rule |
| --- | --- |
| Endpoint | `https://host` or `https://host:port`, a public address. Private and loopback addresses are refused. The host is an IP address or a name in ASCII (the `xn--` form of other letters) without a dot at the end; an IPv4 address is written as four numbers. A port is 1 to 65535 without a leading zero. |
| Bucket | An existing bucket, addressed by path (`https://host/bucket/…`) |
| Prefix | Optional, ends with `/` |
| Region | `us-east-1` when empty |
| Access key, secret access key | Static keys. The secret is stored encrypted with the key of the organization and is never shown again. Enter it again when you change the endpoint, the bucket or the access key. |

The access key needs `s3:PutObject`, `s3:GetObject`, `s3:DeleteObject`, `s3:DeleteObjectVersion`, `s3:ListBucket` and `s3:ListBucketVersions`, and on a versioned bucket also `s3:GetObjectVersion`. AWS S3 needs `s3:DeleteObjectVersion` on a bucket without versions too: there every object has the version `null`, and Werbot deletes expired exports by the version that the listing names. Without the permission they stay in the bucket. The two list permissions belong to the bucket itself, not to its objects. Werbot needs both, also on a bucket without versions: it deletes the exports of the organization by listing what is stored for them. For retention rules and legal holds (Werbot Enterprise) the key needs more rights, among them `s3:GetObjectLegalHold` ([Recording retention](https://docs.werbot.com/enterprise/worm/#the-bucket)). A bucket with a default retention also needs `s3:GetBucketObjectLockConfiguration`: without it the check fails with `delete: AccessDenied`. Allow `s3:AbortMultipartUpload` too: an [export](#export) that fails while it is uploaded removes its parts with it. The check does not test this permission, and parts that stay are only removed by a lifecycle rule ([scaling.md](scaling.md#session-recordings)).

Before it saves, Werbot writes, reads and deletes a small object and then lists the empty place where it was, with 5 seconds for each of the four steps. The object lies where the first chunk of a recording would, `<prefix><organization id>/<random id>/00000000.gz`, with an id that no session has. On a versioned bucket Werbot reads and deletes the exact version it wrote, so the check also tests the permissions for versions, except as said below for a default retention. A failure is `storage check failed: <put|get|delete|list>: <code>`, where the code is the one of S3 (such as `AccessDenied`) or one of `NoSuchKey`, `content mismatch`, `address not usable`, `refused`, `tls`, `timeout`, `not an S3 answer`, `http <status>`, `unknown code` and `request failed`. `address not usable` means that the host name of the endpoint does not resolve or that it leads to an address that Werbot does not connect to, such as a private one. An organization can make 30 checks an hour; the next one is refused with `too many checks of the bucket, try again later` and sends nothing.

The storage must answer as S3 does: a write with an `ETag` header and no body, a deletion of several objects and the lock configuration with the XML documents of S3, setting a retention or a legal hold without a body. Any other success, such as a web page that a proxy sends while the bucket is away, is a failed request with the code `not an S3 answer`: chunks wait in the gateway, and nothing counts as deleted or locked.

The last step sends two requests, one for the versions and one for the objects. A refused one names the permission that is missing, such as `storage check failed: list: AccessDenied (needs s3:ListBucketVersions)`. A storage without a listing of versions must keep no versions; Werbot then asks for the versioning of the bucket, which can need `s3:GetBucketVersioning`; in Cloudflare R2 it does not ask. A listing that names more than was asked for is a failure too. Without `s3:ListBucket` AWS S3 also answers `AccessDenied` for an object that is missing, so a lost part of a recording would look like an outage of the storage.

After a check that passes, nothing of it stays in the bucket, with one exception: a default retention refuses the deletion. Werbot then saves the settings and says that the retention keeps the object. Werbot never deletes it later: remove it yourself when the retention ends. Do not use a bucket with a default event hold ([scaling.md](scaling.md#session-recordings)): the check accepts it, but Werbot cannot delete recordings there.

A refused deletion looks the same whether the retention or a missing permission refused it. So on a bucket with a default retention the check cannot see that `s3:DeleteObjectVersion` is missing. On a bucket without versions it does not see it either. On a versioned bucket without a default retention a key that lacks only that permission fails the check, and the check object stays in the bucket. On a versioned bucket the check also does not see that `s3:DeleteObject` is missing: recordings whose retention has ended then stay listed until you give the permission.

### Where recordings go

The choice is made when a recording starts, and the recording stays there. Recordings made before the bucket was set stay in the storage of the installation and are not copied. New recordings go to the storage of the installation again after you remove the bucket, or while the plan does not include it.

Keep the recording retention of the organization at or above the default retention of the bucket: an object under a retention cannot be deleted before its date ([scaling.md](scaling.md#session-recordings)).

An upload to the own bucket has 5 seconds, and each server runs at most 4 uploads of one organization at once. While the bucket is slow or does not answer, chunks wait in the gateway spool ([failure-modes.md](failure-modes.md#failure-matrix)).

Recordings in the bucket follow the recording retention of the organization: Werbot deletes their objects from the bucket when they expire. While no own bucket is set, it deletes none of them.

### Change or remove the bucket

A new secret, access key or region takes effect at once. The endpoint, the bucket and the prefix are the place of a recording, which it keeps for good: Werbot does not move it. With another endpoint, bucket or prefix, or without an own bucket, the recordings already in the old one cannot be opened until the old settings are set again. Another name of the same server, such as its IP address, is another endpoint.

While a bucket is set, the page counts the recordings of that bucket only, not those of earlier ones. Without a bucket it counts the recordings of all own buckets. The dialog that changes or removes the bucket names the number.

A session that is running during the change keeps its recording in the gateway until the old settings return. It ends with `recording_unavailable` once its unsent data passes 64 MiB. If the old settings never return, what an ended session has not sent stays in the gateway spool: it counts against `WERBOT_GATEWAY_SPOOL_MAX` and can hold new chunks of the organization back by up to 5 s at a time ([failure-modes.md](failure-modes.md#failure-matrix)). Change or remove the bucket while no session of the organization is being recorded.

## Delete the organization

An owner deletes the organization on **Organization, Organization data**, an instance admin under **Instance, Organizations**. Who can do what, the refusals and how to restore are in [organizations.md](organizations.md#suspend-delete-and-restore-an-organization). The data stays for at least 30 days. Then an hourly job, the purge, removes it for good. An active legal hold refuses a deletion. A suspended organization cannot release a hold, so an instance admin resumes it first ([organizations.md](organizations.md#suspend-delete-and-restore-an-organization)). A Community build [counts the holds of Enterprise too](organizations.md#legal-holds-after-a-move-back-to-community).

First end the [support access](support-access.md), then delete. The organization of an MSP can be deleted only after [all its children](msp.md#delete-a-child-or-a-parent) are purged or [detached](msp.md#detach-a-child).

Take what you need before the purge date:

- Download an [export](#export). It has no stored secrets, and recordings can be missing from it. The purge deletes the exports that lie in the storage of the installation.
- With Enterprise password rotation only Werbot knows the passwords that rotation set, and it does not show them. Before you delete the organization, turn rotation off and set a new password on each target yourself. No export has these passwords, and after the purge only a backup of the database from before still has them.

### Idle organizations in a cloud

A server with the license feature `cloud` deletes organizations on the plan Free that nobody uses. No other installation does this. The daily job `orglife.idle` takes an organization only when all of this is true:

- It is active and on the plan Free. When the plan cannot be read, the organization stays.
- It has no resource, no gateway instance and no session, also no ended one.
- For 90 days it was not created, resumed, restored or detached from an MSP, nobody was [active](usage.md#who-is-active) in it, and no browser or CLI session was used there.
- It belongs to no MSP and has no child organizations.
- It has an enabled owner, and no support access is running.
- An instance admin could delete it now: no legal hold covers it, and none of the [other refusals](organizations.md#suspend-delete-and-restore-an-organization) applies.

Then two things happen:

1. Each enabled owner gets an email that names a day, 14 days ahead. A sign-in of any member up to the end of that day (UTC) keeps the organization. When the mail server has accepted an email, the audit log of the organization gets `organization.idle_notice`. The newest of these events counts, of those to people who still are enabled owners. A letter that waits or was refused starts no time, and after 28 days a letter no longer counts.
2. After that day the job asks everything again and deletes the organization. The audit log gets `organization.delete` with `"by": "idle"`, the owners get a second email, and the purge follows after at least 30 days. Until then an owner can restore the organization, unless they own three other organizations on Free. An instance admin can resume it. After either the 90 days begin again.

For the operator:

- **The first run only counts.** It writes `instance.idle_count` to the audit log of the installation and a line to the server log. `organizations` is the number that the next runs would warn, `not_checked` the number that the run had no time for. Read it with `InstanceService/ListInstanceAudit`, action `instance.idle_count`. For the next 24 hours nothing happens. The job has no switch of its own: only [`WERBOT_OUTBOUND=off`](configuration.md#server-werbot-server-server-werbot-server-migrate) stops it, together with all sessions, emails and other jobs. When retention has removed the event, the job counts once more and waits a day again.
- **To keep one organization,** add a resource to it or move it to another plan. A sign-in of a member, or a suspension that you end again, keeps it for another 90 days.
- **Without `WERBOT_SMTP_HOST`** nobody can be warned, so nothing is deleted. The log says so once a day.
- **A plan that keeps the audit log for less than 16 days** forgets the letters before their time is over: the owners get one letter after the other, and nothing is deleted.
- **A database restored from a backup** does not know who signed in after the backup, so an organization can look idle that is in use. Its owners can restore it within the 30 days.
- One run takes up to 5 minutes and warns or deletes at most 500 organizations. The rest waits for the next day. An organization that cannot be deleted is named in the log with the reason and does not hold up the others.

### What the purge does

1. Enterprise modules remove what they keep elsewhere. Today that is the S3 legal holds that Werbot set and that released holds left on recordings. A [module that fails](failure-modes.md#a-module-that-fails) holds the purge back.
2. It deletes the recordings and exports of the organization in the storage of the installation, with all their versions.
3. It deletes the queued jobs of the organization. Emails that are already queued are sent as usual.
4. It destroys the data key. From then on a copy of an encrypted object or secret cannot be read without a backup of the database.
5. It deletes the rows of the organization, then looks into the storage again.
6. It deletes the organization and the accounts of its members who belong to no other organization and are not instance admins.

A purge that has begun cannot be stopped or undone. A server that stops in the middle goes on at a later run. When something forbids the purge, it [waits](failure-modes.md#a-purge-that-waits).

### What stays

- Objects that a retention or a legal hold locks in the bucket of the installation. Werbot never deletes them later: remove them yourself, or with a lifecycle rule, after the lock ends. Recordings of version 1.2 and older were never encrypted, so a locked one stays readable. With Enterprise, `modules_left` in `organization.purged` names objects that keep a legal hold after a hold of Werbot.
- A former bucket or directory of the installation of the same kind as the present one: the purge does not know it, and `organization.purged` does not name it. The operator deletes `orgs/<organization id>/` and `<organization id>/` there ([before you change the storage](configuration.md#session-recordings)).
- Your own bucket, the present one and earlier ones: the purge deletes nothing there. With Enterprise it only turns off the S3 legal holds that Werbot set and that released holds left, in the bucket that is set. When recordings of a released hold lie in a bucket that was removed, does not answer or refuses, the purge [waits for the module](failure-modes.md#a-module-that-fails). Recordings stay under `<prefix><organization id>/`, exports under `<prefix><organization id>/exports/`. Without the key they cannot be opened, except the `manifest.json` of each recording. Delete them yourself.
- Accounts that belong to another organization, also with a disabled membership, and accounts of instance admins. People who were removed from the organization before the purge keep their accounts.
- Downloaded exports, events that audit sinks received, and backups. A database backup from before the purge holds the data key, encrypted with `WERBOT_SECRET_KEY`. With both, what stayed can be read again. In Werbot Cloud these backups are gone after [up to 43 days](https://docs.werbot.com/cloud/data-lifecycle/#backups).
- The events about the organization in the audit log of the installation, with its id and name. The last one, `organization.purged`, lists what stayed and where. It also keeps the id of the account that asked for the deletion, also when that account is deleted.

Other servers can keep opened CA and key store signers and Jira access tokens of the organization in memory until they restart. Restart them if that matters.

## Export

An owner can export the data of the organization as one `tar.gz` file: **Organization → Organization data**, **Start export**. Admins and members do not see the section, and the server refuses them. The export is not a backup and does not have everything: read below what is left out.

### What is in it

| Path | Content |
| --- | --- |
| `README.md` | The description of this archive: its format, what is missing and how to check it |
| `tables/*.ndjson` | Members, resources, policies, sessions, settings and other rows of the organization, one file for each table, without the tables and columns named below |
| `audit/<YYYY-MM>.ndjson` | The audit log that retention has kept, one file for each month (UTC) |
| `queries/<YYYY-MM>.ndjson` | The query log of database, SFTP and MCP sessions that retention has kept, one file for each month (UTC) |
| `recordings/<session id>/` | The signed manifest and the chunks of a session recording, not encrypted |
| `manifest.json` | The files with their SHA-256, `complete`, and the recordings that were skipped |

The archive does not have:

- the secrets that Werbot stores: passwords, private keys, tokens, their hashes and the encryption keys. Some settings that can hide a secret are shortened or left out;
- sign-in sessions, tickets, invitation links and one-time codes, and the error texts of audit sinks and of the health checks of resources;
- the accounts of the members, except id, email, login, name and creation time. People who have left the organization are not in the list of members: the rows name them by their user id only, though the data of an audit event can have an address, such as that of an invitation, and with Werbot Enterprise a stored compliance report can have their names. A person of [support](support-access.md) is not in the list of members either: `tables/support_access_request.ndjson` has their name, without the email address;
- the recordings of sessions that were still running when the export listed the recordings. No list in the archive names them;
- which organization is the parent of a [child of an MSP](msp.md), as a field of its own; events in the audit log and support requests can name it;
- what retention has deleted, before the export or while it was made;
- a recording that Werbot could not read. The next section is about these.

`README.md` in the archive has the full list.

**The archive can still hold secrets.** Recordings show what people typed and saw, logged queries have their text, and the audit log has commands and reasons as people wrote them. The file is not encrypted once you have downloaded it. Keep it as safe as the systems it is about.

### Exports that are not complete

One recording that cannot be read does not stop the export. Werbot leaves it out, lists it, and the page shows **Not complete** with the number instead of **Ready**. Such an archive is not a full copy of the recordings. Read `manifest.json` in it: `complete` is `false`, and `skipped_recordings` has the session id and the reason for each recording.

| Reason | Meaning |
| --- | --- |
| `storage_removed` | The recording lies in a storage that is not configured now, such as an own bucket that was removed or replaced, or a former storage of the installation |
| `key_lost` | The data key of the recording is lost or was replaced |
| `chunk_missing` | The storage does not have all parts of the recording |
| `chain_mismatch` | The recording is damaged |
| `not_finished` | The session has ended, but its gateway never delivered the end of the recording |

`complete` is `true` when nothing was skipped. It says nothing about sessions of which Werbot never got a recording. For `storage_removed`, set the old bucket again, or ask the operator when the installation changed its storage; for `key_lost`, [restore the key](#restore-a-lost-key). Then make a new export.

### Start and download

Starting an export needs a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions). Werbot makes the export in the background, which can take hours; you can leave the page. An organization makes one export at a time: while one is waiting or running, however long, the button is closed and the API answers `an export of the organization is not finished yet`. After that one export is possible in 24 hours, counted from the start of the last one. An export that failed does not count, except one that filled the disk of the server (`disk_full`): after it the next one is possible an hour after its start. The page shows the time of the next possible start, and the API answers `next export possible at <time>: too many requests`. Export works while the plan is frozen. In a suspended organization, and in one that waits for its deletion, the owner can still start and download it ([organizations.md](organizations.md#suspend-delete-and-restore-an-organization)). After the purge begins, nothing can be started or downloaded.

A ready export can be downloaded for 7 days or until a newer one [replaces](#a-new-export-replaces-the-earlier-one) it, by any owner, as often as needed. Each download needs a fresh second factor too:

- The page asks for the factor when the last one is more than 5 minutes old, then the browser gets the file. Starting the same download again later asks again.
- A download that runs goes on, however long it takes. It ends when the client takes no data for 5 minutes, and when the server that sends it stops. A client that takes nothing at all from an HTTP/2 connection to the server loses it after 2 to 4 minutes.
- There are no byte ranges: a download that broke off starts again from the beginning. A file that was cut is shorter than the size the server announced, so the browser reports it as failed.
- Each server sends at most 2 downloads of one organization at once. A third one gets the status 503.
- The address `/api/exports/<export id>` works only with the browser session of an owner, not with a CLI or agent token.

The server answers 503 with `the export cannot be read now` while the storage does not answer. It answers the same for good when the export lies in an own bucket that was changed or removed: set the old bucket again within the 7 days, or make a new export. It also does so for an export in a former storage of the installation: ask the operator, who can set that storage again.

Two answers with the status 500 do not go away when you try again: `the data key of this export is lost` ([restore the key](#restore-a-lost-key); when it was replaced for good, make a new export) and `the stored export is damaged or missing` (make a new export). The browser shows only that the download failed; the text is in the answer, and the cause is in the server log as `organization export: download failed`.

The start, the end and each download are in the audit log as `org_export.start`, `org_export.ready` or `org_export.failed`, and `org_export.download`; `org_export.replaced` is written for an export whose place a newer one took. `org_export.ready` and `org_export.download` have `complete` and the number of skipped recordings.

### A new export replaces the earlier one

At most two exports of an organization that are encrypted with the same data key are ready at a time: the one that became ready last, and an earlier one if fewer recordings are missing in it. When a new export becomes ready, Werbot compares it with the ready ones of its data key:

- The earlier export is replaced when the new one skipped the same number of recordings or fewer.
- An earlier export that skipped fewer recordings than the new one stays, until its 7 days are over or a later export is as good. Of several such exports only the one with the fewest skipped recordings stays. It does not stay when it lies in an own bucket that was replaced or removed: nobody can open it then. An export from before the organization set its first own bucket, or from before its plan stopped using the bucket, can still be downloaded and stays.

An export that is encrypted with another data key than the new one is never replaced, wherever it lies. It cannot be downloaded until the lost key is [restored](#restore-a-lost-key), but it stays **Ready** until its 7 days are over and is then deleted like any other. When it lies in an own bucket whose secret was encrypted with the lost key too, its file stays there until the key is back or the owner enters the secret again.

A replaced export is shown as **Replaced**, or as **Replaced, not complete** when recordings are missing in it, with the start time of the export that took its place, and cannot be downloaded any more. An export that fails or is still running replaces nothing.

**Download an export that you want to keep before you start the next one.** The new one is no copy of the old one plus the news: recordings, audit events and queries that retention deleted in between are only in the old one. The number of skipped recordings does not count them.

A download that runs while its export is replaced either ends with the whole file or breaks off with an error.

### Where it is stored

The export goes to the storage that new recordings of the organization go to: that of the installation, or the [own bucket](#own-recording-bucket). Its object key is `<export id>/export.tar.gz` under `orgs/<organization id>/exports/`, or under `<prefix><organization id>/exports/` in an own bucket. It is encrypted with a key derived from the data key of the organization, so the file cannot be read straight from the storage. The size on the page is that of the encrypted file.

After 7 days the export is **Expired**, or **Expired, not complete** when recordings are missing in it, and Werbot deletes its file, normally within an hour. The file of a replaced export goes the same way, normally sooner. A file that a default retention of the bucket locks stays until the lock ends. A file in an own bucket that was changed or removed stays there: Werbot does not delete it.

A server that is killed during the upload can leave parts of it in an S3 bucket, where no list of objects shows them. Add the lifecycle rule for incomplete uploads to an own bucket too ([scaling.md](scaling.md#session-recordings)).

### Limits and failures

- An attempt may take 6 hours. While it reads the recordings and stores them, it must get 6 MiB, 100 recordings or 1,000 chunks done in every 10 minutes, else it ends. So a bucket that hardly answers does not hold up the exports of other organizations. The time that the tables and events need before the first recording does not count for this.
- `manifest.json` may have 64 MiB, which is enough for about 400,000 recordings.
- Recordings are read one after another, and only the chunks of one recording are read at the same time. So for many recordings of a single chunk, such as those of short commands and agents, the speed of the storage decides which limit comes first. From an S3 storage that needs 50 ms for each answer, about 300,000 of them are read in 6 hours, and the time ends first. With 20 ms the time would be enough for more than 400,000, and `manifest.json` is full first.
- In an S3 storage the encrypted file may have 312 GiB (10,000 parts of 32 MiB).
- The server that makes the export needs free space in `WERBOT_DATA_DIR` for the largest table, the largest month of events or the largest recording of the organization, uncompressed.
- Without an S3 storage the archives lie in `WERBOT_DATA_DIR` too, on the same disk as the recordings of all organizations. An archive is about as large as all recordings of the organization together. The disk needs room for up to three of each organization that exports: two ready ones and the one that is being written. A replaced one can stay beside them for up to an hour. Each change of the data key adds up to two more, which stay until their 7 days are over. Use S3 for the recordings of an installation whose organizations export a lot ([scaling.md](scaling.md#disk-space-for-exports)).

An attempt that fails is made again after 1 minute, 10 minutes, 1 hour and 3 hours, from the beginning. An attempt that was too slow or too large, that filled the disk, or that failed only because ready exports need a lost data key, is not made again. Then the export is **Failed** with one of these codes:

| Code | Meaning | What to do |
| --- | --- | --- |
| `too_slow` | An attempt took more than 6 hours, or its storage hardly answered: neither 6 MiB nor 100 recordings nor 1,000 chunks in 10 minutes. The server log says which | Check the speed of the storage. After 6 hours a new export would most likely take as long; a shorter retention of recordings makes it smaller |
| `timeout` | The storage did not answer in time | Check the storage, then start a new export |
| `too_large` | The archive is over one of the limits above | A shorter retention of recordings makes the next export smaller |
| `disk_full` | The disk of the server is full. What was written of this export is deleted | Ask the operator to free space or to set up S3 for the recordings, then start a new export. It is possible an hour after the start of this one |
| `key_lost` | The data key of the organization is lost or was replaced. An export makes no new key in place of a lost one that a recording, a secret or a ready export still needs | [Restore the key](#restore-a-lost-key). When it is lost for good and only exports were encrypted with it, a new export works after the 7 days of those that are ready: the page names that time, and so does `refused_until` in the server log line `organization export failed` and in the audit event. Only exports are refused. When the organization gets a new key before, because someone stores a secret for example, a new export works with that one, and the older ones stay until their time is over. The lost key can then no longer simply be put back, so do this only when it is lost for good |
| `interrupted` | The server crashed in the last attempt, or the job was cancelled | Start a new export |
| `failed` | Anything else | Look for `organization export failed` in the server log |
| Any other | Mostly the code of a request to the storage, such as `AccessDenied` or `address not usable` | Check the bucket and its permissions |

A server that is stopped gives its export back, and another one, or the same one after its start, begins it again at once. After a crash the export goes on as **Running** and begins again after more than 6 hours ([scaling.md](scaling.md#postgresql)).

### Check the archive

`README.md` in the archive has the commands. They do not need Werbot. They check:

1. The files against the SHA-256 in `manifest.json`.
2. Each recording against its own signed manifest: the number of chunks, their size, the hash chain and the signature.

`manifest.json` of the archive is not signed, so the first check finds damage but does not prove where the archive comes from. The signature of a recording does, when you compare its `public_key` with the key of the installation. The operator reads the public half in the database and gives it to you in another way than with the archive:

```sql
SELECT encode(public_key, 'base64') FROM signing_key;
```
