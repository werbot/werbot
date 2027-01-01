---
title: Key stores (KMS and HSM)
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise keeps CA keys in an external key store instead of the server's database: **AWS KMS** (`aws_kms`), **Google Cloud KMS** (`gcp_kms`), **Azure Key Vault** or Managed HSM (`azure_kv`), or an HSM through **PKCS #11** (`pkcs11`). It needs a [license](/enterprise/license/) with the feature `kms`.

A store can hold an organization's user, target and host CA keys and the OAuth signing key of the installation. The private key never leaves the store: Werbot keeps the key's reference and its public key, and the server asks the store for every signature. How keys move in and out, and what a store costs per connection, is in [SSH CA for targets](/ssh-ca/#ca-keys-in-a-key-store).

## Set up a store

Owners and admins manage the stores of their organization in **Organization → Key stores**: one card per kind, at most one store per kind. **Set up** opens the form of the kind; the settings are only the ones below, with no address field: the kind sets the host it calls.

| Kind | Settings | Secret |
| --- | --- | --- |
| `aws_kms` | `region` (for example `eu-west-1`), `access_key_id` | the secret access key |
| `gcp_kms` | `key_ring` (`projects/<project>/locations/<location>/keyRings/<key ring>`), `protection_level` (`HSM` or `SOFTWARE`) | a service account key (JSON) |
| `azure_kv` | `vault_url`, `tenant_id`, `client_id`, `hsm` (a Managed HSM) | the client secret of the Entra application |
| `pkcs11` | `module_path` (the PKCS #11 library on the server, see [PKCS #11](#pkcs-11)), `token_label` (1 to 32 bytes, no control characters) | the token user PIN |

Only static credentials are supported for now; the federated logins of [secret stores](/enterprise/secrets/) do not apply to key stores yet. The secret is write-only: it is sealed with the [key of the organization](/organization-data/#keys) and never shown again. An empty secret on **Save** keeps the stored one.

**Save** first calls the store with the new settings and the secret, and stores nothing if that call fails. **Test** calls the store with the stored settings and answers `<operation> <error code>` on failure (for example `ListKeys AccessDeniedException`), never a provider message. Creating, changing and deleting a store asks for your second factor again and is audited (`key_store.create`, `key_store.update` with `secret_changed`, `key_store.delete`). The API is `werbot.ee.v1.KeyStoreService` (`List`, `Create`, `Update`, `Delete`, `Test`).

## Clients

The server talks to each store with its own client: AWS through the AWS SDK KMS client, built without the SDK's configuration loader, so no `AWS_*` variable, shared credentials file or instance metadata is read and no call is retried; Google Cloud KMS and Azure Key Vault through their REST APIs. The AWS client calls the store region's KMS host, or the installation's `WERBOT_KMS_AWS_ENDPOINT` ([configuration](/configuration/)) when set: a FIPS or VPC endpoint, the same on every server. An organization cannot set an endpoint of its own. Clients never use a proxy (`HTTPS_PROXY` is ignored for them): a server that reaches the internet only through a proxy cannot use cloud key stores. Creating a key waits at most 5 seconds, its self-check signature and every later signature 5 seconds each, a connection test 10 seconds; the 30-second limit of each HTTP call is only a backstop. Gateways never call a store.

## Permissions

Give the credential only what Werbot calls:

- **AWS**: `kms:CreateKey`, `kms:TagResource`, `kms:GetPublicKey`, `kms:Sign`, `kms:ListKeys` (the test).
- **Google Cloud**: `cloudkms.cryptoKeys.create`, `cloudkms.cryptoKeyVersions.get`, `cloudkms.cryptoKeyVersions.viewPublicKey`, `cloudkms.cryptoKeyVersions.useToSign`, `cloudkms.keyRings.get` (the test), on the key ring.
- **Azure**: keys create, sign, get and list on the vault (or the Managed HSM's local roles with the same rights).
- **PKCS #11**: the user PIN of the token; Werbot logs in as the token user, generates EC key pairs and signs with them.

## The keys Werbot makes

A rotation into a store creates one ECDSA P-256 key named `werbot-<purpose>-<UTC yyyymmddthhmmss>` and signs a self-check with it before anything changes. On AWS it is an `ECC_NIST_P256` key for `SIGN_VERIFY` with the tags `werbot-org` (the organization ID) and `werbot-name` (the key name); on Google Cloud a key `EC_SIGN_P256_SHA256` in the key ring at its protection level; on Azure a `P-256` key of type `EC`, or `EC-HSM` with `hsm` set or on a Managed HSM, with the tag `werbot-org`; on a PKCS #11 token a P-256 key pair labelled with the name and a random 16-byte `CKA_ID`, which Werbot keeps as `id:<hex>`. Each certificate or token costs one signature. Each certificate signed by a key store waits for one key store round trip: about 30 ms plus that round trip for a connection to an `ssh_ca` resource.

Werbot never deletes a key in a store. The previous key stays after **Finish rotation**, and a key made for a rotation that then failed is logged as `orphaned key store key` with its kind and reference. Delete them in the store when nothing needs them.

Signatures of all organizations that share an account, project or vault count against the provider's request limits. Defaults at the time of writing: AWS KMS 1,000 ECC `Sign` requests per second per account and Region; Azure Key Vault 2,000 transactions per 10 seconds per vault for HSM ECC keys; Google Cloud KMS about 666 HSM P-256 signatures per minute per Region. Check the provider's current quotas against your session start rate; [SSH CA for targets](/ssh-ca/#ca-keys-in-a-key-store) has the details.

## The OAuth signing key

Only [instance admins](/organizations/#instance-admins) who are owners or admins of the current organization rotate the installation's OAuth signing key, and only into the stores of that organization. `/oauth/keys` serves the current and the next key during the rotation, and the next key signs one minute after the start. Relying parties that pin this server's JWKS (for example an uploaded JWKS in GCP workload identity federation) must load the new key before then.

## Stores in use

A store is in use while a current or next key of the organization (or the OAuth key) is in it; its card shows **In use**.

- **Delete** is refused (`key store in use`). Rotate the keys out first; the keys in the store stay there after a delete.
- **Save** may change only the credentials: the access key (`aws_kms`), the tenant and client IDs (`azure_kv`) and the secret. Other settings would point the stored keys at another place and are refused with `key store in use`.

After **Save** with new credentials, each server keeps signing with the old credentials for the keys it has already used, until a signature with them fails; only then does it load the stored settings again. Revoke the old credential once the new one is saved: the next signature of each such key may then fail once with `key store unavailable`, and the one after it uses the new credentials. This holds for every kind; [PKCS #11](#pkcs-11) adds its own session rules.

Two cases still break the keys of a store, and both fail closed: certificates and tokens of those keys are refused with `key store unavailable`, and no built-in key signs instead.

- A rotation that starts in the same moment as a **Delete** of its store can leave a key whose store row is gone. Create the store again with the same account and credentials: the key is still in the provider.
- New credentials of another AWS account (an access key ID does not name its account) make every stored key of the store unreachable. Restore the previous credentials.

## License

Without the feature `kms` no store kind is offered, the rotate dialog shows no **Key store** field and keys in stores cannot sign. When the license expires, stores can no longer be created or changed (`license expired`); **Test** and **Delete** keep working, and keys in stores keep signing while the license is enforced.

## PKCS #11

The `pkcs11` kind loads the token's library into the server process, so it needs a `werbot-server-ee` built with cgo for Linux or macOS. A build without cgo still lists the kind but refuses its settings with `kms: pkcs11 requires a cgo build of werbot-server-ee`.

Before it loads a library, the server checks `module_path` again each time and refuses a path that is not:

- absolute and clean;
- under `/usr/lib`, `/usr/lib64`, `/usr/local/lib` or `/opt`;
- ending in `.so` or `.dylib`;
- an existing regular file reached without a symbolic link;
- closed to writes by group and others;
- owned by root or by the user the server runs as.

A short window remains between the check and the load. Only someone who can write to the library's directory on the server can use it, so keep that directory owned by root and closed to writes by others.

The server loads the library and logs in to the token once per library, token and PIN, and that session pool serves every key that uses them, also across organizations; **Test** logs in with a session of its own and closes it. A wrong PIN answers `Configure login failed`; a library or token label that is not found answers `Configure module or token not found` (**Save** refuses with `key store test failed:` and the same text).

While a store is in use only its PIN can change. **Save** with a new PIN closes the old session: the next signature of each key the server has already used may fail once with `key store unavailable`, and the one after it succeeds with the new session.

Because organizations with the same library, token and PIN share one session pool, a **Save** that changes the PIN or a **Delete** in one of them closes the pool for the others too: their next signature of each key already used may fail once in the same way. **Save** and **Delete** close sessions only on the server that handles them. Other servers of the installation keep their sessions, including those of a deleted store's token, open until they restart.

PKCS #11 cannot cancel a call. A signature the HSM never answers keeps its token session busy, but the certificate or token request waiting for it is cut off after 5 seconds with `key store unavailable`. Waiting for a free token session is bounded by the same 5 seconds.

The tests run the kind against SoftHSM.
