---
title: Secret stores
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise adds six [secret store](/vault/) kinds next to Vault and OpenBao: **AWS Secrets Manager** (`aws_sm`), **Google Secret Manager** (`gcp_sm`), **Azure Key Vault** (`azure_kv`), **CyberArk Conjur** (`conjur`), **CyberArk Central Credential Provider** (`cyberark_ccp`) and **Delinea Secret Server** (`delinea_ss`). They need a [license](/enterprise/license/) with the feature `cloud_secrets`.

A store of these kinds works like a Vault store. Owners and admins add one on **Organization → Secret stores**: pick the kind, the address, the login method and its settings, and the gateway pools that may use it. A resource credential then refers to a secret in it, and the gateway reads the value when a session opens. Values are never cached. A stored login secret (an access key, a client secret, an API key, a password) is write-only: it goes in the request, is stored sealed and is never shown again. Changing the address, the CA, the login method or its settings needs the secret again (`changing the store settings needs the auth secret again`).

Without the feature these kinds are not offered and their references refuse sessions with `credential store unavailable`; the gateway never calls the store. When the license expires, existing references keep working, but the stores' settings are read-only and new references to them are refused (`license expired`). A store can always be deleted once no credential refers to it.

## Kinds at a glance

| Kind | Reference | Key `#<key>` | Version `?version=` | Address |
| --- | --- | --- | --- | --- |
| `aws_sm` | `aws://<store>/<name or ARN>` | optional: a field of a JSON value | a version id (UUID) or a stage (`AWSCURRENT`, `AWSPENDING`, a custom stage) | `https://secretsmanager.<region>.amazonaws.com`; the form fills it from the region, edit it for China regions (`.amazonaws.com.cn`) |
| `gcp_sm` | `gcp://<store>/<project>/<secret>` or `<project>/<location>/<secret>` | optional | a version number or an alias | `https://secretmanager.googleapis.com` or `https://secretmanager.<location>.rep.googleapis.com` |
| `azure_kv` | `azure://<store>/<secret name>` | optional | a version (32 hex digits) | `https://<vault>.vault.azure.net` (also `.vault.azure.cn`, `.vault.usgovcloudapi.net`) |
| `conjur` | `conjur://<store>/<variable id>` | optional | an integer from 1 | the Conjur URL |
| `cyberark_ccp` | `ccp://<store>/<safe>/<object>` | an account field, default `Content` | not allowed | the CCP web service URL, `https` only |
| `delinea_ss` | `delinea://<store>/<secret id>#<field slug>` | required: the field slug | not allowed | the Secret Server URL |

Without a key a reference reads the whole value. With a key the value must be a JSON object and the key names one of its string fields (AWS, Google, Azure, Conjur). For CCP the key names a field of the account (default `Content`); for Delinea the key is the field slug and the field's value is returned as is. Leave the version out to follow rotation: a reference with any version, alias or stage is pinned and is never read again after a refused login. That includes `?version=latest` (Google) and `?version=AWSCURRENT` (AWS).

## Login methods

Gateways log in with the workload identity of their pool where the store accepts it: a short-lived JWT (`sub` `gateway:<pool_id>`, ES256, issuer `WERBOT_PUBLIC_URL`, JWKS `<WERBOT_PUBLIC_URL>/oauth/keys`) or a client certificate of the organization's workload CA (`CN=gateway:<pool_id>`, valid 1 hour). **Show** in the **Workload identity** panel gives the CA (PEM), the issuer and the JWKS URL; the panel copies the CA and the JWKS document. A stored secret is the fallback.

| Kind | Method | Gateway proves | Settings |
| --- | --- | --- | --- |
| `aws_sm` | `roles_anywhere` | workload certificate | `region`, `trust_anchor_arn`, `profile_arn`, `role_arn` |
| `aws_sm` | `web_identity` | workload JWT | `region`, `role_arn`, `audience` (default `sts.amazonaws.com`) |
| `aws_sm` | `access_key` | stored secret access key | `region`, `access_key_id` |
| `gcp_sm` | `wif_x509` | workload certificate | `provider`, `service_account` (optional) |
| `gcp_sm` | `wif_oidc` | workload JWT | `provider`, `service_account` (optional), `audience` (default `https://iam.googleapis.com/<provider>`) |
| `gcp_sm` | `service_account_key` | stored service account key (JSON) | none |
| `azure_kv` | `client_secret` | stored client secret | `tenant_id`, `client_id` |
| `azure_kv` | `federated` | workload JWT | `tenant_id`, `client_id`, `audience` (default `api://AzureADTokenExchange`) |
| `conjur` | `api_key` | stored host API key | `account`, `login` |
| `cyberark_ccp` | `client_cert` | workload certificate | `app_id` |
| `delinea_ss` | `client_credentials` | stored client secret | `platform_url`, `client_id` |
| `delinea_ss` | `password` | stored service user password | `username` |

The JWT issuer must be a public `https://` URL the provider can fetch the JWKS from: AWS takes no port in it, Google refuses a self-signed JWKS certificate. Test servers on `http://127.0.0.1` cannot use the JWT methods.

### AWS Secrets Manager

- **Roles Anywhere.** Create a trust anchor from the workload CA (PEM), a profile, and a role whose trust policy allows `rolesanywhere.amazonaws.com` with the condition `aws:PrincipalTag/x509Subject/CN` equal to `gateway:<pool_id>`. The gateway signs `CreateSession` with its workload key.
- **Web identity.** Add an IAM OIDC identity provider with the Werbot issuer (the public `https://` URL, no port) and the audience `sts.amazonaws.com`, and a role that trusts it for `sub` `gateway:<pool_id>`. The gateway calls `AssumeRoleWithWebIdentity` (session `werbot-gateway`, 15 minutes).
- **Access key.** An IAM user's key with read access to the secrets. It does not rotate by itself; prefer one of the two above.

The role needs `secretsmanager:GetSecretValue` and, for references read together, `secretsmanager:BatchGetSecretValue` (up to 20 secrets a call).

### Google Secret Manager

- **Workload identity federation (certificate).** Create a workload identity pool with an X.509 provider whose trust store holds the workload CA, and map `google.subject=assertion.subject.dn.cn`. `provider` is `projects/<number>/locations/global/workloadIdentityPools/<pool>/providers/<id>`.
- **Workload identity federation (JWT).** Create an OIDC provider for the Werbot issuer. Upload the JWKS document (at most 8 keys) and upload it again after the server's OAuth key rotates. Map `google.subject=assertion.sub`.
- With `service_account` the gateway impersonates that account (`iamcredentials.generateAccessToken`); without it the federated principal needs `roles/secretmanager.secretAccessor` itself.
- **Service account key.** The JSON key of an account with `roles/secretmanager.secretAccessor`.

Values are checked against their CRC32C checksum.

### Azure Key Vault

- **Client secret** is the documented default: an app registration with a client secret and the role **Key Vault Secrets User** on the vault.
- **Federated credential.** Add a federated credential to the app: issuer the Werbot issuer, subject `gateway:<pool_id>`, audience `api://AzureADTokenExchange`. A new credential may take a few minutes to apply (`AADSTS70021` meanwhile). Entra documents RS256 for federation; Werbot signs ES256, so this method is not guaranteed until the live check below.

The vault's cloud (public, China, US Government) picks the Entra login host and the token scope.

### CyberArk Conjur

The host's API key (`account`, host `login` such as `host/werbot/gateway`). Keyless login through `authn-jwt` is not available: Conjur accepts only RS256 JWTs and the Werbot workload JWT is ES256. The access token is kept for 5 minutes. References read together use one batch request; a binary value (`406`) is read alone.

### CyberArk Central Credential Provider

Define the application `app_id` with certificate attribute authentication (the client certificate's `CN`, `gateway:<pool_id>`). The CCP web server (IIS) must require client certificates and trust the workload CA. Safe and object names and `app_id` must not contain `+`, `&` or `%`.

`APPAP004E` (safe or object not found) is `credential reference not found` whatever the HTTP status. While the CPM changes the password (`PasswordChangeInProcess`, or `APPAP282E` with `FailRequestOnPasswordChange`) a first read takes the current value or is refused with `credential store unavailable`.

### Delinea Secret Server

- **Platform client.** A Delinea Platform service account client with the scope `xpmheadless`; `platform_url` is the tenant URL, for example `https://<tenant>.delinea.app`. The Platform is a login host: it is trusted through the system roots, never through the store's `ca_pem`.
- **Service user.** A Secret Server user, logging in with the password grant at `<address>/oauth2/token`.

The token is kept until 60 seconds before it expires; a `401` logs in once more. A reference reads `GET <address>/api/v1/secrets/<id>/fields/<slug>`.

## Rotation

When the target refuses the credential at login, the gateway reads the reference once more and retries once with a different value (as for [Vault references](/vault/#credential-references)):

- **AWS:** `AWSCURRENT` again, and `AWSPENDING` when the current value is the refused one (a rotation in progress).
- **CCP:** while the CPM changes the password, the gateway polls every 2 seconds for up to 10 seconds, then takes the new value; a longer change ends the session.
- **Others:** the current version again.

A pinned reference is never read again.

## Network

Store clients dial through the gateway, like resource targets: no proxy (`HTTPS_PROXY` has no effect), no redirects, TLS 1.2 or later, at most 1 MiB per answer. The store's `ca_pem` is trusted only for the store address; the vendors' login hosts (AWS STS and Roles Anywhere, Google STS and IAM credentials, Entra, the Delinea Platform) use the system roots. A gateway that reaches the internet only through a proxy cannot use cloud store kinds. A standalone gateway reaches private store addresses as it reaches targets; the [embedded gateway](/configuration/#embedded-gateway) refuses loopback and link-local addresses and the hosts of `WERBOT_DATABASE_URL`.

## Refusals

| Cause | Session refusal |
| --- | --- |
| Store unreachable, login refused, TLS error, `5xx`, `429`, `401` | `credential store unavailable` |
| Secret, version or field missing, or access denied (`404`, `403`, `APPAP004E`), a key that is not a string field | `credential reference not found` |
| Kind not in the gateway binary or not licensed | `credential store unavailable`, without a store request |
| No instance of the gateway pool runs the `secrets` module | `Gateway pool is missing a required module, contact your administrator`; in a pool of `werbot` and `werbot-server-ee` gateways, sessions of resources with these references open only on instances that run the module |

Health probes log in to each store of the probed resources (no value is read; CCP has no separate login and is not probed); a failed login marks those resources `unhealthy` with `credential store unavailable`. See [failure modes](/failure-modes/) and [Vault refusals](/vault/#refusals).

## Live checks

These kinds are tested against fakes written from the vendors' documentation (and AWS against moto). Before a release they are checked against the real services: Roles Anywhere `CreateSession`, STS web identity with the Werbot issuer, Google X.509 and OIDC federation and the regional endpoint, Entra federated ES256 and client secret in each cloud, Conjur API-key login and batch `406`, CCP certificate login and the `APPAP282E`/`APPAP004E` statuses, Delinea Platform and password logins and `fields/<slug>`.
