# Export of a Werbot organization

<!-- status -->

## Files

| Path | Content |
| --- | --- |
| `manifest.json` | The list of the files with their size and SHA-256, and the list of the recordings that were skipped |
| `tables/<table>.ndjson` | The rows of one table, one JSON object per line |
| `audit/<YYYY-MM>.ndjson` | The audit events of one month (UTC) |
| `queries/<YYYY-MM>.ndjson` | The logged database queries of one month (UTC) |
| `recordings/<session id>/manifest.json` | The signed manifest of one session recording |
| `recordings/<session id>/<number>.gz` | The chunks of that recording, numbered from `00000000` without gaps |

`tables/organization.ndjson` is the organization itself and `tables/users.ndjson` its members. A month without events has no file. `schema_version` in `manifest.json` is the version of the database schema that the columns belong to.

A binary value, such as the content of a compliance report in `tables/ee_report_run.ndjson`, is written as hexadecimal digits after `\x`. A table without rows has an empty file. The chunks of a recording are gzip files. Unpacked and joined in the order of their numbers they are one asciicast v2 file (terminal sessions) or one JSON object per line (query logs). In the directory of the recording:

```sh
find . -name '*.gz' | sort | xargs cat | gunzip > ../recording.cast
```

## What is not in the archive

- The secrets that Werbot stores: passwords, private keys, tokens and their hashes. The columns and tables that hold them are left out.
- Parts of the settings of resources, audit sinks, secret stores, key stores, identity providers, chat channels and event streams. The addresses of Elasticsearch and MCP servers, the LLM API, audit sinks, SAML metadata and sign-in, the Teams service, Azure key vaults and the endpoints of Shared Signals transmitters are shortened to scheme, host and port, because a path or a query can hold a token. The same happens to the audience of a secret store and to the Teams conversation for broadcasts when they look like an address. A field for a host, such as the address of a syslog or QRadar sink, is `null` when it holds more than a host and a port. Of a field for CA certificates only the certificates are taken. The SAML metadata document and the access key ids of AWS logins are left out. Settings that this version of Werbot does not know are left out.
- Sign-in sessions, tickets, invitation links and one-time codes, the error texts of audit sinks and of the health checks of resources, and a few technical columns such as the ids of encryption keys.
- Columns about the installation or other organizations. `tables/users.ndjson` has the id, email, login, name and creation time of each member and nothing else of the account. Somebody who has left the organization is not in that file: the rows of sessions, approvals, audit events and other tables name such a person by the user id only. A support engineer of the installation who has or had temporary access is not in that file either: `tables/support_access_request.ndjson` has the name of that person, the reason and the times of the access, but no email address. `support_request_id` in `tables/session.ndjson` and in the data of an audit event is the id of that row: the person had this access then. The data of an audit event can still have an address, for example that of an invitation, and a stored compliance report in `tables/ee_report_run.ndjson` can have the names of people who have left.
- The recordings of sessions that were still running at `created_at`. They are not in the list of skipped recordings.
- Recordings, audit events and queries that Werbot deleted at the end of their retention, before the export or while it was made. They are not in that list either.
- Terminal recordings that never reached Werbot: when nothing of one was delivered, for example because its gateway was lost, Werbot has no recording of that session and cannot list it as skipped.
- The recordings listed in `skipped_recordings` of `manifest.json`.

A session in `tables/session.ndjson` without a folder under `recordings/` and without an entry in `skipped_recordings` is therefore one of these: it was still running, its recording was deleted by retention, its gateway delivered nothing, or Werbot does not record that kind of session. The archive does not always show which.

The archive can still hold secrets that people used: recordings show what was typed and displayed in a session, the logged queries have their text, and the tables and the audit events have commands, arguments of tools and reasons as people wrote them. Keep it as safe as the systems it is about.

`created_at` in `manifest.json` is the time when the list of recordings was read. The tables, the audit events and the queries were read before it, one after another, while people went on working. A row in one table can therefore refer to a row that another table does not have yet, or no longer has, and a recording can belong to a session that `tables/session.ndjson` does not have or shows as running.

## Skipped recordings

`complete` in `manifest.json` is `true` exactly when `skipped_recordings` is empty: every recording that Werbot had of the sessions that had ended by `created_at` is in the archive, except those that retention deleted while the export was made. When it is `false`, this archive is not a full copy of the recordings. Each entry has the session id and one reason:

| Reason | Meaning |
| --- | --- |
| `storage_removed` | The recording lies in a storage that is no longer configured: the bucket of the organization was removed or replaced, or the installation changed its storage |
| `key_lost` | The data key that the recording was encrypted with is lost or was replaced by another one |
| `chunk_missing` | The storage does not have all chunks of the recording |
| `chain_mismatch` | The recording is damaged: a chunk does not open, or the chunks do not match the signed manifest |
| `not_finished` | The session has ended, but its gateway never delivered the end of the recording |

No file of a skipped recording is in the archive. The row of its session in `tables/session.ndjson` and its logged queries in `queries/` can be there.

## Check the files

`files` in `manifest.json` lists every file of the archive except two kinds:

- `manifest.json` itself.
- The chunks `recordings/<session id>/<number>.gz`. The file `recordings/<session id>/manifest.json` beside them is listed and says how many chunks there are, how many bytes they have together and what their hash chain ends with. Check them as described below. A missing, additional or changed chunk fails that check.

Any other file that is not listed does not belong to the archive. To check the listed files, run this in the directory of the unpacked archive. It needs `jq`. On Linux:

```sh
jq -r '.files[] | "\(.sha256)  \(.path)"' manifest.json | sha256sum -c --quiet
```

On macOS:

```sh
jq -r '.files[] | "\(.sha256)  \(.path)"' manifest.json | shasum -a 256 -c --quiet
```

It prints nothing when every listed file is as it was written, and names each file that is not.

## Check a recording

Werbot checks a recording in the same way when it shows `Recording verified` on the page of the session, and it left out of this archive what did not pass the check of the chain. The steps below repeat it without Werbot.

`recordings/<session id>/manifest.json` has the fields `version`, `manifest`, `signature` and `public_key`. `manifest` holds the session id, the number of chunks, the sum of their sizes in bytes and `final_hash`. Run the commands in the directory of the recording. They need `jq`, `xxd` and `openssl`.

Step 3 needs OpenSSL 3 or later. `openssl version` shows what you have: `LibreSSL`, which macOS brings, and `OpenSSL 1` are not enough, and step 3 then prints an error or the list of options instead of a verdict. On macOS install OpenSSL, for example with `brew install openssl`, and use its `openssl` in step 3.

1. Check that `session_id` is the name of the directory, and compare the number and the size of the chunks:

   ```sh
   jq .manifest manifest.json
   find . -name '*.gz' | wc -l
   find . -name '*.gz' | sort | xargs cat | wc -c
   ```

2. Compute the hash chain over the files as they are, still compressed. It starts with 32 zero bytes, and each step is the SHA-256 of the previous hash followed by the chunk: `hash(n) = SHA-256(hash(n-1) || chunk(n))`. The last hash must be `final_hash`. The loop takes some seconds for each 1,000 chunks:

   ```sh
   h=$(printf '0%.0s' $(seq 64))
   for f in *.gz; do
     h=$({ printf %s "$h" | xxd -r -p; cat "$f"; } | openssl dgst -sha256 -r | cut -d' ' -f1)
   done
   echo "$h"
   jq -r .manifest.final_hash manifest.json
   ```

3. Check the ed25519 signature. The signed text is the value of `manifest` as compact JSON, with the keys in alphabetical order and without a line break at the end. The answer must be `Signature Verified Successfully`:

   ```sh
   d=$(mktemp -d)
   jq -cjS .manifest manifest.json > "$d/signed"
   jq -r .signature manifest.json | openssl base64 -d -A > "$d/signature"
   { printf 302a300506032b6570032100 | xxd -r -p; jq -r .public_key manifest.json | openssl base64 -d -A; } > "$d/key.der"
   openssl pkeyutl -verify -pubin -inkey "$d/key.der" -keyform DER -rawin -in "$d/signed" -sigfile "$d/signature"
   ```

4. Compare `public_key` with the key of the Werbot installation. Every installation has one key for all its recordings. Its operator reads the public half in the database and must give it to you in another way than with this archive:

   ```sql
   SELECT encode(public_key, 'base64') FROM signing_key;
   ```

What this proves depends on step 4:

- With the key from the operator, steps 1 to 3 prove that the recording is the one that this installation signed when the session ended, with no chunk changed, missing, added or moved.
- Without it, they prove only that the chunks, the manifest and the signature fit together. That finds damage. It does not show who made the recording: whoever can change the archive can also compute a new chain and sign it with a key of their own. If all recordings carry the same `public_key`, that shows only that one key signed them.

They do not prove that the recording has everything. For a session with `end_reason` `gateway_lost` in `tables/session.ndjson` the gateway had not reported the end when the export was made, so the last part of its recording may be missing. The same is true for `recording_unavailable`: the gateway could not keep the recording. Werbot signed what had arrived.

`manifest.json` of the archive is not signed. It finds damage, and it does not prove where the archive comes from.
