---
title: Password rotation
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise changes the password of a resource after its last session ends, so a password a person saw during a session stops working. It needs a [license](/enterprise/license/) with the feature `rotation` and gateways that run `werbot-server-ee`.

## What rotates

Rotation works for resources of type `postgres`, `mysql` (MySQL and MariaDB), `mongodb` and `ssh`. It changes only the primary credential, and only when that credential is a stored password. A `vault://` or other store reference is never rotated: the store owns that secret. A private key is not rotated either.

Owners and admins turn it on per resource in **Resources, Password rotation**. Each row shows the switch, the state of the last rotation, its failed attempts, its last error and when the state changed. Turning rotation on or off asks for your second factor again and is audited as `rotation_policy.set`. Turning it on applies to every session that ends afterwards: the end of one that was open already starts a rotation about half a minute later. The API is `werbot.ee.v1.RotationService` (`List`, `Set`).

## How a rotation runs

When a session of a resource with rotation ends, its gateway instance waits until no other session of that resource is open on it. Then:

1. The gateway asks the server for the rotation. The server answers busy while another session of the resource is open in the pool or another instance holds the rotation. Otherwise it leases the rotation to this instance for 2 minutes and names the new password: 32 random bytes, kept sealed until the rotation ends.
2. The gateway first tries to log in with the new password. If that works, an earlier rotation already set it and its result was lost: nothing is changed.
3. The gateway sets the new password on the target and logs in with it.
4. If that login fails, the gateway sets the old password back.
5. The gateway reports the result. Only then does the server store the new password as the primary credential.

One instance rotates a resource at a time. A rotation whose result never reaches the server is retried when its lease expires, if the organization still has the feature.

Every end of a session counts, whatever ended it. When the gateway cannot ask for the rotation itself, the server makes it due about 30 seconds after it learns of the end, and an instance of the pool runs it. The server learns of the end when a gateway that lost its connection or restarted is back, or within 2.5 minutes after a gateway went silent or was removed. If the pool has no instance then, the rotation waits for one. Several sessions of one resource that end this way give one rotation.

While the organization is suspended or waits for its deletion nothing rotates. The rotation runs after the organization is resumed or restored. If the deletion goes through, Werbot never changes these passwords: set new ones on the targets yourself.

If the server refuses the result because the license or the [plan of the organization](/enterprise/#organizations-and-plans) lost the feature meanwhile, the gateway sets the old password back: Werbot did not store the new one.

Step 2 makes one failed login with the new password on every rotation. Count it in the target's lockout policy: an account that locks after a few failed logins can lock itself this way.

## Setting the password

| Type | With an admin credential | Without |
| --- | --- | --- |
| `postgres` | `ALTER ROLE <user> PASSWORD` as the admin, with a SCRAM-SHA-256 verifier: the password never reaches the server | The account changes its own password (`ALTER ROLE CURRENT_USER`) |
| `mysql` | `ALTER USER '<user>'@'<host>'` as the admin; the account must exist on exactly one host, else the rotation fails with `account <user> has N hosts` | MySQL: `ALTER USER CURRENT_USER() … REPLACE '<old>'`; MariaDB: without `REPLACE` |
| `mongodb` | `updateUser` as the admin in the resource's authentication database | The account changes its own password; it needs the `changeOwnPassword` action, else the rotation fails and the old password stays |
| `ssh` | `chpasswd` run by the admin login, with `sudo -n` unless the admin is `root` | Not possible: `admin credential required for ssh rotation` |

The admin credential is the resource's **Admin credential** (resource page, Credentials): a login name and a password. For SSH, the admin login needs this sudoers line, and nothing else:

```text
rotator ALL=(root) NOPASSWD: /usr/sbin/chpasswd
```

The password reaches `chpasswd` on its standard input, never on a command line. A login with `:`, a line break or another control character is refused before the gateway connects. The SSH host key of the resource must be pinned, or a host CA set: the gateway never trusts a key on first use, so an unpinned host refuses the rotation with `host key not pinned`.

MySQL and MariaDB connections clear `NO_BACKSLASH_ESCAPES` from the session `sql_mode`, so the server's mode does not matter.

## States, retries and email

| State | Meaning |
| --- | --- |
| Never rotated | No session has ended since rotation was turned on. |
| Pending | A rotation runs, or waits for its retry, for a gateway, for the end of another session, or until the organization is active again. |
| May be applied | An attempt failed and the old password could not be set back: the target may hold the new password, which Werbot keeps and tries first. |
| Done | The target and Werbot hold the new password. |
| Failed | Werbot stopped after 3 attempts, or an admin changed the credential during the rotation. The stored password is unchanged. |

A failed attempt is retried after 1 minute, then after 10 minutes, on the instance that owns the resource, even without a new session. After the third failure the state is **Failed**, and the next session end starts a new rotation. Owners and admins get an email when a rotation fails for good, and at once when the target may already hold the new password.

The error of a failed attempt never holds a password or a statement: a refused change names only its class (an SQLSTATE, a MySQL error number, MongoDB error codes, the `chpasswd` exit code or a timeout).

## Windows of the old password

The server stores the new password about a second after the target took it. A session that starts on another gateway instance in that second gets the old password and may fail to log in; a second attempt works.

If an admin changes the primary credential while a rotation runs, the admin's value wins: the rotation fails with `credential changed during rotation` and its new password is dropped.

## Audit

Every result is audited as `credential.rotate` of the resource, with `result` (`done` or `failed`), the attempt count and, for a failure, whether the target may hold the new password and the error. The audit never holds a password.

## License

Without the feature the page and the API refuse, and gateways do not rotate. A target can then still hold a new password that only Werbot has, and sessions fail to log in:

- The feature went while a rotation ran, and the old password could not be set back. The gateway logs `rotation: rotate failed` with `the target keeps the new password`.
- A rotation was waiting for its retry, in the state **May be applied** or because its result was lost.

Werbot keeps the new password and retries within an hour after the feature returns. To end this sooner, reset the password on the target and enter it as the primary credential of the resource.

After the license expires, rotations keep running and rotation can still be turned off, but not turned on, until a new license is uploaded.
