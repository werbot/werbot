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

The chunks of a recording are gzip files. Unpacked and joined in the order of their numbers they are one asciicast v2 file (terminal sessions) or one JSON object per line (query logs):

```sh
cat recordings/<session id>/*.gz | gunzip > recording.cast
```

## What is not in the archive

- Passwords, private keys, tokens and their hashes. The columns and tables that hold them are left out.
- Recordings that were not finished when the export was made: those of running sessions, and those whose gateway has not delivered the end yet. They are not in the list of skipped recordings.
- Recordings, audit events and queries that Werbot had already deleted at the end of their retention.
- The recordings listed in `skipped_recordings` of `manifest.json`.

The tables were read one after another while people went on working. A row in one table can therefore refer to a row that another table does not have yet, or no longer has.

## Skipped recordings

`complete` in `manifest.json` is `true` exactly when `skipped_recordings` is empty: every finished recording is in the archive. When it is `false`, this archive is not a full copy of the recordings. Each entry has the session id and one reason:

| Reason | Meaning |
| --- | --- |
| `storage_removed` | The recording lies in a storage that is no longer configured: the bucket of the organization was removed or replaced, or the installation changed its storage |
| `key_lost` | The data key that the recording was encrypted with is lost or was replaced by another one |
| `chunk_missing` | The storage does not have all chunks of the recording |
| `chain_mismatch` | The recording is damaged: a chunk does not open, or the chunks do not match the signed manifest |

Nothing of a skipped recording is in the archive.

## Check the files

`files` in `manifest.json` lists every file of the archive except two kinds:

- `manifest.json` itself.
- The chunks `recordings/<session id>/<number>.gz`. The file `recordings/<session id>/manifest.json` beside them is listed and says how many chunks there are, how many bytes they have together and what their hash chain ends with. Check them as described below. A missing, additional or changed chunk fails that check.

Any other file that is not listed does not belong to the archive. To check the listed files, run this in the directory of the unpacked archive (`jq` and `sha256sum`, or `shasum -a 256` on macOS):

```sh
jq -r '.files[] | "\(.sha256)  \(.path)"' manifest.json | sha256sum -c --quiet
```

## Check a recording

Werbot checks a recording in the same way when it shows `Recording verified` on the page of the session, and it left out of this archive what did not pass the check of the chain. The steps below repeat it without Werbot.

`recordings/<session id>/manifest.json` has the fields `version`, `manifest`, `signature` and `public_key`. `manifest` holds the session id, the number of chunks, the sum of their sizes in bytes and `final_hash`. Run the commands in the directory of the recording (`jq`, `xxd` and OpenSSL 3).

1. Check that `session_id` is the name of the directory, and compare the number and the size of the chunks:

   ```sh
   jq .manifest manifest.json
   ls *.gz | wc -l
   cat *.gz | wc -c
   ```

2. Compute the hash chain over the files as they are, still compressed. It starts with 32 zero bytes, and each step is the SHA-256 of the previous hash followed by the chunk: `hash(n) = SHA-256(hash(n-1) || chunk(n))`. The last hash must be `final_hash`:

   ```sh
   h=$(printf '0%.0s' $(seq 64))
   for f in *.gz; do
     h=$({ printf %s "$h" | xxd -r -p; cat "$f"; } | openssl dgst -sha256 -r | cut -d' ' -f1)
   done
   echo "$h"
   jq -r .manifest.final_hash manifest.json
   ```

3. Check the ed25519 signature. The signed text is the value of `manifest` as compact JSON, with the keys in alphabetical order and without a line break at the end:

   ```sh
   jq -cjS .manifest manifest.json > /tmp/signed
   jq -r .signature manifest.json | openssl base64 -d -A > /tmp/signature
   { printf 302a300506032b6570032100 | xxd -r -p; jq -r .public_key manifest.json | openssl base64 -d -A; } > /tmp/key.der
   openssl pkeyutl -verify -pubin -inkey /tmp/key.der -keyform DER -rawin -in /tmp/signed -sigfile /tmp/signature
   ```

4. Compare `public_key` with the key of the Werbot installation. Every installation has one key for all its recordings. Its operator reads the public half in the database and must give it to you in another way than with this archive:

   ```sql
   SELECT encode(public_key, 'base64') FROM signing_key;
   ```

What this proves depends on step 4:

- With the key from the operator, steps 1 to 3 prove that the recording is the one that this installation signed when the session ended, with no chunk changed, missing, added or moved.
- Without it, they prove only that the chunks, the manifest and the signature fit together. That finds damage. It does not show who made the recording: whoever can change the archive can also compute a new chain and sign it with a key of their own. If all recordings carry the same `public_key`, that shows only that one key signed them.

`manifest.json` of the archive is not signed. It finds damage, and it does not prove where the archive comes from.
