---
title: PII masking
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise can mask personal data in the output of sessions: card numbers, IBANs, e-mail addresses, phone numbers and national IDs. The gateway masks the output before the client, the recording, live view observers and moderators see it, so nothing unmasked is stored. A rule names whose sessions on which resources are masked, what to look for and how to replace it. It needs a [license](/enterprise/license/) with the feature `pii_masking` and gateways that run `werbot-server-ee`.

## Rules

Owners and admins open **Policies, PII masking** and click **New rule**:

| Field | Meaning |
| --- | --- |
| Name | 1 to 64 characters, unique in the organization. |
| Who | All users, or users (at most 100) and teams (at most 20), and **All agents**. All users covers their [agents](/agents/) too; a user's rules also cover the user's agents. |
| Resources | 1 to 100 resources, or 1 to 8 labels that must all match. |
| Detectors | The built-in detectors below. A new rule has all of them but US SSN; a rule saved with no detector at all gets these defaults. |
| Custom detectors | At most 20, each a name (`^[a-z][a-z0-9_]{0,31}$`, not a built-in name) and an RE2 expression of at most 1024 bytes that does not match the empty string. |
| Mode | **Mask**, **Redact** or **Hash**, see below. |
| Exempt columns | At most 100 database column names (MongoDB field names) whose values are left as they are, with `*` and `?` wildcards, in any case: `order_*`, `id`. |
| Enabled | A rule turned off masks nothing. |

When several enabled rules cover a session, it gets the detectors of all of them, the strictest mode (Redact over Hash over Mask) and only the exempt columns every one of them names.

**Test on sample** in the editor masks a text of at most 64 KiB with the rule as it stands, without saving anything; in Hash mode it uses a random key, so its labels differ from the sessions'.

Creating, changing and deleting a rule ask for your second factor again and are audited as `pii_rule.create`, `pii_rule.update` and `pii_rule.delete` with the rule's name, mode, detectors and custom detector names (never their expressions). `pii_rule.update` also has `enabled`: whether the rule is on after the change. A change applies to sessions that start once the gateways have the new snapshot. A person's running session keeps the rules it started with. If no rule covered it at its start, it stays unmasked until it ends, even if a new rule, a changed label or a new team member brings it under a rule later, and it may run on a gateway without the module. To end such a session, use **Terminate** on its page. In contrast, an agent's warm `mcp`, `db_query` or `http_request` session, and the session its run token opened on a web application, closes when the gateway gets the change, and the run's next call or request opens a new session under the new rules (the run itself goes on). An agent's `ssh_exec` already running finishes with the rules it started with. The API is `werbot.ee.v1.PIIService` (`ListRules`, `CreateRule`, `UpdateRule`, `DeleteRule`, `TestRule`).

## Detectors

| Detector | Finds |
| --- | --- |
| `card` | Payment card numbers: 12 to 19 digits of a card network prefix with a valid Luhn check digit, whole or in groups with one space, `-` or `.` between them. |
| `iban` | IBANs of the length of their country with a valid MOD 97-10 check, in any case, with or without a space after every four characters. |
| `email` | E-mail addresses. |
| `phone` | `+` and 8 to 15 digits, or digit groups in a usual national layout with separators; a run of digits without `+` or separators is not a phone number. |
| `us_ssn` | US social security numbers written `ddd-dd-dddd` or `ddd dd dddd`. It has no checksum and causes false positives; off by default. |
| `ru_inn` | Russian INN: 10 or 12 digits with their check digits. |
| `ru_snils` | Russian SNILS: 11 digits, whole or written `ddd-ddd-ddd dd`, with its check number. |

Detectors look through terminal colours and other escape sequences inside a value. Expect false positives: `ru_inn` matches about one in ten 10-digit numbers, Unix timestamps among them, and a build stamp or version written like a phone number is masked as one.

## Modes

| Mode | `card 4111 1111 1111 1111` becomes |
| --- | --- |
| Mask | `card ****1111`: the last four characters stay; an e-mail address keeps its domain (`****@example.com`), a custom detector keeps nothing (`****`). |
| Redact | `card [pii:card]`, with the name of the detector. |
| Hash | `card [pii:card:0x…]`: a keyed HMAC-SHA256 of the value, 16 hex digits. The same value gives the same label in every session of the organization and a different one in another organization, so you can follow a value through recordings without seeing it. |

The key of Hash mode is made when the first Hash rule is saved and stored encrypted in the database. A gateway gets it for each session that needs it and keeps it only in that session's memory.

## Where output is masked

- **Terminals and commands.** SSH, Telnet, console and exec output, line by line. A line is masked when it ends or when the output pauses for 25 ms; a line over 64 KiB is masked in parts.
- **Databases.** The values of PostgreSQL, MySQL and MongoDB replies and the texts of database errors; JSON columns as documents. A changed value that is not text (a number, a date) comes back as NULL. The query log, and so moderators, gets the masked lines.
- **Elasticsearch and MCP.** Response bodies and messages as JSON documents, read whole up to 64 MiB. In JSON only values are masked, never keys.
- **Web applications.** The body of each answer of a `site`, JSON or UTF-8 text, read whole. Images and fonts pass unread: the filter does not see personal data inside a picture, such as a scan. Event streams and every other format are refused, and so are WebSocket and gRPC, so parts of a web interface such as Grafana do not work under a rule. Such a rule fits HTTP APIs best.

Each protocol's details: [gateways](/gateway/#output-filters).

## Restricted sessions

A session a rule covers may not use a channel the gateway cannot mask. These are refused before the session starts: file transfer (`scp`, `sftp`, `rsync`), port forwarding and datagrams; a PostgreSQL `COPY` fails and the session goes on. A session of a type the gateway cannot mask, such as Redis, is refused with `PII masking is not supported for <type> <kind> sessions`.

If masking fails during a session (an error, a reply the gateway cannot pass through it), the session ends with `PII filter failed`; nothing unmasked reaches the client or the recording.

## Gateways

A session that an enabled rule covers opens only on gateway instances that run the module. A pool without one refuses it with `Gateway pool is missing a required module, contact your administrator` ([mixed pools](/enterprise/#mixed-gateway-pools)). PII masking does not limit where other sessions open. A gateway with the module that cannot read the rules refuses the organization's sessions until a later snapshot succeeds; one that cannot get the Hash key refuses the sessions of Hash rules with `PII filter failed`.

Metrics of the gateways: `werbot_ee_pii_matches_total{detector}` (values masked) and `werbot_ee_pii_part_errors_total` (rule sets the gateway could not read). They count, and never hold a value.

## Command explanations

When an approver asks for a [command explanation](/llm/#explain), the command text sent to the LLM is first redacted with the detectors of all enabled rules of the organization.

## Limits

- Input is never masked. Its echo is masked when a value reaches the gateway whole, or as a held run of digits (below).
- Encoded output (base64, hex) is not recognised.
- After a 25 ms pause, the end of a line that is a run of digits, with spaces, `-` or `.` between them, starting after a space or punctuation, waits for the next output, the end of the line or the end of the session; at most its last 37 bytes wait, and more digits or separators keep them waiting. So a card number or ID typed or printed in parts is masked whole. A digits-only answer at a prompt, or a counter at the end of a line (progress, countdown), shows its last digits only once the next byte arrives. Of a longer run, a card number or ID before the waiting part is written whole and masked; only a custom match longer than 37 bytes, or one with letters, may still be written in parts.
- Other values whose parts reach the gateway more than 25 ms apart, for example an IBAN or a phone number with brackets paced by the user, are not masked.
- A value over 1 KiB, such as a long custom match, in a line over 64 KiB may not be masked.
- MySQL: a row longer than one packet ends the reply with ERR 1317; the info text of an OK packet (server counters) is not masked; a client that asks for session tracking may misread replies. Binary strings (`VARBINARY`, `BLOB`) come back changed, as text does.
- Web applications: response headers (redirects, cookies, file names) are not masked. The answers a session holds at one time share 64 MiB; one that does not fit is refused with `502`, and the session goes on. Several large answers that arrive together can all be refused. A charset named only inside a document is not looked at. JSON that is cut off or repeats a name, sent as a script or a style sheet, and JSON behind a prefix other than `)]}'` are read as text, so values written with JSON escapes in it are not recognised.
- A NULL in place of a changed value can fail a client that expects a value, for example in a `NOT NULL` column.

## License

Without the feature the page and the API refuse, and sessions run without masking. After the license expires, masking keeps working and rules can still be turned off or deleted, but not created or changed until a new license is uploaded.
