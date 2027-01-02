# Audit export

Werbot sends its audit log, session events and the query log of database, SFTP and MCP sessions to your SIEM or log pipeline. Owners and admins manage the export sinks on the web UI page **Settings → Audit export** (`/settings/audit-export`) or through `AuditSinkService`. Creating, changing, deleting a sink and moving its cursor need a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions) when the user has one. A sink exports the events of its organization only: events of the installation (`instance.*`, `license.set`, `license.delete`) belong to no organization, and instance admins read them on **Instance, Audit log** ([organizations.md](organizations.md#audit)).

This page is about sending events to another system all the time. To take the data of an organization away as a file, an owner makes an [export of the organization](organization-data.md#export). It does not have everything either: the [list](organization-data.md#what-is-in-it) says what is left out. The two do not depend on each other:

| | Audit export | Export of the organization |
| --- | --- | --- |
| Runs | All the time, for each enabled sink | Once for each start, at most one in 24 hours |
| Has | Audit events, session events and logged queries that are new since the sink was created or [reset](#reset) | The tables of the organization without stored secrets and sign-ins, the audit log and the logged queries that retention has kept, and the recordings of ended sessions that Werbot could read ([what is missing](organization-data.md#exports-that-are-not-complete)) |
| Goes to | Your receiver, in the format of the sink | One `tar.gz` file that an owner downloads, with the rows as JSON lines |
| Who | Owners and admins | Owners only |

An export of the organization does not move the cursor of a sink and does not replace one: it has no OCSF format, and it is deleted after 7 days, or when a newer one [replaces](organization-data.md#a-new-export-replaces-the-earlier-one) it. Its own events `org_export.*` go to the sinks with the category `audit`.

An organization that is suspended or waits for its deletion can still be exported, and its sinks go on sending until the purge deletes them. Events that a sink had not delivered by then are lost. A [blocked](failure-modes.md#a-blocked-organization) organization cannot be exported, and its sinks wait: they send what they held back when it is active or suspended again. The purge deletes the exports in the storage of the installation. Those in an own bucket stay there and cannot be opened any more ([organization-data.md](organization-data.md#delete-the-organization)).

## Sinks

| Kind | Transport | Formats |
| --- | --- | --- |
| `webhook` | `POST <url>` with a JSON array of events, signed per [Standard Webhooks](https://www.standardwebhooks.com/) | `ocsf`, `native` |
| `syslog` | RFC 5424 messages over TLS, octet-counted per RFC 5425, a new connection per batch; port `6514` by default | `ocsf`, `native`, `cef` |
| `otlp` | OTLP/HTTP logs, `POST <url>/v1/logs` with `application/x-protobuf` (no gRPC) | `ocsf`, `native` |

These are the core kinds. A build with modules (Werbot Enterprise) adds more: see [Sink kinds](#sink-kinds).

- **Name**: lowercase letters, digits and dashes, unique in the organization. The kind cannot change after Create; delete the sink and create a new one instead.
- **Enabled**: only enabled sinks are exported. `AuditSinkService.Create` and `Update` store the value sent, so an API request without `enabled` stores a disabled sink; the web UI always sends it.
- **Categories** (at least one):

| Category | Events |
| --- | --- |
| `audit` | Every audit event except `session.*` and `recording.*`. `export.gap` goes only to the sink it names, with any categories (see [Retention](#retention)). |
| `sessions` | `session.*` and `recording.*` audit events. |
| `queries` | Query log lines (SQL, Redis, MongoDB, Elasticsearch, SFTP `file`), except tool calls. |
| `tool_calls` | MCP tool calls (`kind = tool_call`). |

A category change applies to new events only: nothing is sent again for the past. Use [Reset](#reset) for that.

- **Secret** (write only: answers carry `has_secret`, never the value):
  - `webhook`: `whsec_<base64 of 24 to 64 bytes>`. Leave it empty on Create and Werbot generates one; it is shown once, so copy it then. A new secret on Update keeps the previous one valid for 24 hours: both signatures are sent.
  - `syslog`: the PEM client certificate and its key, for mTLS. A client certificate needs TLS.
  - `otlp`: a JSON object of headers, for example `{"authorization": "Bearer …"}`. Changing the url of an OTLP sink with headers needs the headers again, so a bearer token never goes to a new address it was not given for.
- **`ca_pem`**: the receiver's CA. Set, it is the only CA trusted (also for `https://` urls); empty, the system roots are used. TLS 1.2 or later.
- **`max_octets`** (syslog): 2048 to 65536, empty is 8192. A longer message is cut on a UTF-8 boundary; for whole events use the webhook or OTLP sink.

## Sink kinds

The server keeps a registry of sink kinds: the core kinds above, and the kinds that modules add when the server starts. `AuditSinkService.ListSinkKinds` lists them by name with their formats and the license feature they need (empty for a core kind). The web UI offers a module kind only while the license grants its feature and has not expired.

- **Module kinds** configure the sink with `config_json`, a JSON object of at most 16384 bytes that the kind checks (`config` stays empty). The secret is write only, as for the core kinds. Changing `config_json` of a sink with a stored secret needs the secret again, so a token never follows a new endpoint it was not given for.
- **License.** Without a grant of its feature a module sink is not exported: it fails with the last error `feature not licensed` and its cursor stays. Create, Update, Reset and Send test answer `feature not licensed`; List and Delete still work. After the license expires a module sink keeps exporting, and an admin may still disable it (an Update that only turns `enabled` off and changes nothing else) or delete it; Send test still works. Nothing else changes until the license is renewed: Create, any other Update and Reset answer `license expired`.
- **Unknown kind.** A sink whose kind is no longer registered (its module was removed, or the server was switched from Werbot Enterprise to the community build) stays in the list with its `config_json`. It fails with `unknown sink kind` and its cursor stays, so it continues from the same event once the kind is back. Create, Update and Reset answer `unknown sink kind` and Send test reports it; delete the sink to stop the failure alert.
- **Limits.** Each kind sets its batch size (500 events by default), batch bytes (1 MiB by default) and delivery timeout (15 s by default, at most 5 minutes 30 seconds). Send test waits at most 60 seconds.
- **Late events.** A kind may accept events only within a time window (`MaxEventAge`), as some SIEM ingestion APIs do. An event older than the window, counting the kind's delivery timeout, is still delivered, with the delivery time as its time; the kind receives the original time separately and marks the event as late. The counter `werbot_audit_sink_late_total{sink}` ([scaling.md](scaling.md#metrics)) counts these events. The core kinds have no window.

## Formats

- `native`: the Werbot event as JSON: `id`, `org_id`, `category`, `action` (`query.<kind>` for query events), `time`, `actor` (`kind`, `user_id`, `login`, `email`, `agent_run_id`, `agent`), `target`, `ip`, `session_id`, `session_kind`, `data`, `query`. An event that support access caused has `data.support_request_id`, query events too: its `actor.login` is the name of the person in the request, which they chose, not a login of the organization.
- `ocsf`: [OCSF](https://schema.ocsf.io/) 1.9.0. `metadata.profiles` always holds `host` and `record_integrity`, and `security_control` on events with a policy decision (allow or deny); `metadata.uid` is the event id. Events of an agent carry the sponsor in `actor.user`, the agent in `actor.invoked_by` and the run in `unmapped.werbot.agent_run_id`; the request of a support access is in `unmapped.werbot.data.support_request_id`.
- `leef`: IBM QRadar LEEF 2.0 with the TAB delimiter, `LEEF:2.0|Werbot|Werbot|<version>|<class_uid>-<activity_id>|x09|<attributes>`, for the kinds that take it (the QRadar kind of Werbot Enterprise). The event id is the OCSF class and activity; `deploy/qradar/werbot-qidmap.csv` maps every id to a QRadar QID. The request of a support access is the attribute `supportRequestId`.
- `cef`: ArcSight CEF 0, `CEF:0|Werbot|Werbot|<version>|<name>|<name>|<severity>|<extensions>`, for syslog sinks only. Severity is 3 (informational), 7 (medium: a refusal or a failed MFA) or 9 (high: a detection finding). The request of a support access is `cs4` (`cs4Label=supportRequest`).

The syslog `MSGID`, the CEF name and the OTLP `EventName` are the OCSF class name for query events (`datastore_activity`, `file_hosting`, `api_activity`) and in the `ocsf` format; otherwise the audit action.

### OCSF classes

| Class | Werbot events |
| --- | --- |
| 2004 Detection Finding | `export.gap`, `access.break_glass`, `agent.run.pause`, an agent's `session.deny` of the `secrets` or `egress` class |
| 3002 Authentication | `auth.login`, `cli.login`, `auth.mfa.fail`, `auth.logout`, `cli.logout`, `cli_session.revoke`, `mfa.challenge.confirm` |
| 3003 Authorize Session | `session.deny`, `access.grant.create`, `access.grant.revoke`, `access.request.*`, `access.break_glass.review`, `approval.*` |
| 3004 Entity Management | `*.create`, `*.add`, `*.update`, `*.delete` and similar of other objects; `resource.host_key.pin`, `agent.run.start`/`end`/`resume`, `ca.rotation.*`, `audit_sink.disabled` |
| 3006 Group Management | `team.*` |
| 3007 User Management | `auth.setup`, `auth.password_reset`, `member.accept`, `member.create.deny`, `member.invite`, `member.remove`, `member.role_update`, `profile.*`, `mfa.factor.*`, `ssh_key.*` |
| 3008 Role Management | `access.binding.create`, `access.binding.delete` |
| 4001 Network Activity | `session.start`/`end`/`terminate` of `telnet`, `tcp`, `udp` and other resources |
| 4007 SSH Activity | sessions of `ssh` resources |
| 4014 Tunnel Activity | `ssh -L` stream sessions |
| 6003 API Activity | sessions of `mcp` resources, MCP tool calls, `secret.fetch` (activity 99 Other, `api.operation` `secret.fetch`), any other action |
| 6005 Datastore Activity | sessions and queries of `postgres`, `mysql`, `redis`, `mongodb`, `elasticsearch` |
| 6006 File Hosting Activity | SFTP and SCP file operations |

`session.found` has the class of its session and the activity 99 Other. A gateway writes it when it is back after the server ended the session with `gateway_lost`: the session still runs, and another `session.end` follows. When the session ended while the gateway was away, the second `session.end` can also come without `session.found` ([failure-modes.md](failure-modes.md#a-gateway-without-a-link-to-the-server)). Do not count a session as over by `session.end` with the reason `gateway_lost` alone.

### Record integrity

Every `ocsf` event carries an `attestation_list` with one attestation of the sink's hash chain: `chain_uid` is the sink id, `fingerprint` is `{algorithm_id: 3 (SHA-256), encoding_id: 1 (hex), value}`, and `prev_event` holds the id and fingerprint of the event before it. To check it, keep the raw bytes of each event and compute:

1. `body` = the event bytes with the last member `,"attestation_list":[…]` removed and `}` put back.
2. `h` = SHA-256(`prev` ‖ `body`), where `prev` is the decoded fingerprint of the previous event, or 32 zero bytes for the first event of the chain.
3. `h` in hex must equal `fingerprint.value`, and `prev_event.fingerprint.value` must equal the previous event's fingerprint.

The chain spans both streams of a sink. After a [Reset](#reset) it goes on from the last delivered event: events sent again get new fingerprints.

## Delivery guarantees

- **At least once.** The export never drops an event (only [retention](#retention) can, and then writes `export.gap`): a batch is read, delivered, and only then the cursor moves, in the same transaction. A timeout, an error or a restart sends the batch again, so deduplicate by `metadata.uid` (OCSF) or `id` (native, CEF `externalId`, OTLP attribute `werbot.event.id`). A webhook retry of the same batch keeps its `webhook-id`.
- **Order per sink.** Events go out in transaction id order (`xid`, then `id`), never out of order within a stream; an earlier transaction that commits later is delivered first, never skipped. Query events are ordered by the transaction that ingested their recording chunk, minutes after the query ran. Their `time` is when the line was ingested; the query ran at `query.t` (`native`).
- **Two streams.** Audit and session events form one stream, query log lines the other; each has its own cursor. A run of one sink delivers the audit stream first, then the queries stream, for 60 seconds plus the delivery in progress; a delivery is never started when the job's time left is shorter than the kind's timeout, so that batch waits for the next run. While the audit stream has a large backlog, query events wait for the next runs (a delay only).
- **One executor per sink.** Every 5 seconds the `audit.export.schedule` job queues an `audit.export` job per enabled sink; an advisory lock lets only one replica deliver a sink at a time.
- **Long transactions delay export.** A batch reads only events below the oldest write transaction still running on the PostgreSQL cluster, so no later commit can slip in behind the cursor. Any long-running write transaction, in any database of the cluster, holds export back until it ends. Set `idle_in_transaction_session_timeout` on the cluster so a forgotten session cannot stall it, above the longest sink delivery (5 minutes 30 seconds for Splunk HEC with acknowledgement), for example `10min`: an export run keeps its transaction open while the sink delivers, and a shorter value ends it and sends the batch again.
- **Syslog has no acknowledgement.** RFC 5425 has no application-level ack: a syslog batch counts as delivered when every frame was written, the TLS `close_notify` was sent and the receiver closed its side without an error. A receiver must close the connection after `close_notify`; one that keeps it open makes every delivery fail after 15 seconds. For a strict guarantee use the webhook or OTLP sink.
- **Retries.** A failed delivery is retried after 5 s, 10 s, 20 s … up to 1 hour. A `429` or `503` with `Retry-After` (seconds) waits that long (5 s to 1 hour). `410 Gone` disables the sink (`audit_sink.disabled`, last error `gone (410)`). Any other status is an error; the response body is never read. Redirects are not followed.
- **One bad event blocks its sink.** An event the receiver always refuses (for example `413`) is retried forever and the failure alert fires. Move the cursor past it with [Reset](#reset) and a later time; the reset is audited.
- Each delivery has 15 seconds, so a slow but working receiver holds one of the 4 export workers of a replica for up to about 75 seconds per run; four such sinks fill the queue of a replica.
- **Replica stops and crashes.** A stopping replica waits 5 seconds for running export jobs, then cancels them; another replica picks them up again without counting a retry attempt. After a crash, the export job a sink had on that replica stays `running` until River rescues it after 10 minutes, so that sink may wait up to about 10 minutes before another replica continues; sinks whose jobs ran elsewhere are not affected.

## Webhook signature

Each request carries `webhook-id` (`<first event id>_<last event id>_<16 hex of the body's SHA-256>`), `webhook-timestamp` (Unix seconds) and `webhook-signature` (`v1,<base64 HMAC-SHA256>` of `<id>.<timestamp>.<body>`, two space-separated signatures during a secret rotation). Check it on the raw body:

```go
func verify(secret string, h http.Header, body []byte) bool {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return false
	}
	ts, err := strconv.ParseInt(h.Get("webhook-timestamp"), 10, 64)
	if err != nil || time.Since(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		return false // replayed or the clocks differ
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%d.", h.Get("webhook-id"), ts)
	mac.Write(body)
	want := []byte("v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	for _, sig := range strings.Fields(h.Get("webhook-signature")) {
		if hmac.Equal([]byte(sig), want) {
			return true
		}
	}
	return false
}
```

Any Standard Webhooks library verifies it too.

## Receiver examples

OpenTelemetry Collector (contrib) with an OTLP/HTTP receiver for an `otlp` sink (url `https://collector.example.com:4318`) and a syslog receiver with mTLS for a `syslog` sink:

```yaml
receivers:
  otlp:
    protocols:
      http:
        endpoint: 0.0.0.0:4318
        tls:
          cert_file: /certs/server.crt
          key_file: /certs/server.key
  syslog:
    protocol: rfc5424
    enable_octet_counting: true
    tcp:
      listen_address: 0.0.0.0:6514
      tls:
        cert_file: /certs/server.crt
        key_file: /certs/server.key
        client_ca_file: /certs/clients-ca.crt # asks for the sink's client certificate
exporters:
  debug: {}
service:
  pipelines:
    logs:
      receivers: [otlp, syslog]
      exporters: [debug]
```

rsyslog with the `gtls` driver (Alpine: packages `rsyslog` and `rsyslog-tls`):

```
global(
  net.enableDNS="off"
  DefaultNetstreamDriver="gtls"
  DefaultNetstreamDriverCAFile="/etc/rsyslog.d/clients-ca.pem"
  DefaultNetstreamDriverCertFile="/etc/rsyslog.d/server.pem"
  DefaultNetstreamDriverKeyFile="/etc/rsyslog.d/server-key.pem"
  maxMessageSize="64k"
)
module(load="imtcp" StreamDriver.Name="gtls" StreamDriver.Mode="1" StreamDriver.AuthMode="x509/certvalid")
input(type="imtcp" port="6514")
if $app-name == "werbot" then /var/log/werbot-audit.log
```

Werbot writes APP-NAME `werbot`, facility 13 (log audit) and severity informational, warning or critical. `maxMessageSize` must be at least the sink's `max_octets` (rsyslog's default 8k cuts longer frames). `net.enableDNS="off"` avoids a reverse DNS lookup of up to 5 seconds per new connection, and Werbot opens one per batch. Alpine's rsyslog (GnuTLS) negotiates TLS 1.2 only; Werbot accepts it. Use `StreamDriver.AuthMode="anon"` when the sink sends no client certificate. Put the receiver's CA in the sink's `ca_pem` unless a public CA signed it.

## Retention

- `WERBOT_AUDIT_RETENTION` ([configuration.md](configuration.md#server-werbot-server-server-werbot-server-migrate)) keeps audit and query events for at least `720h`, or forever when empty. Events are stored in monthly tables (UTC) and the daily `audit.retention` job drops a whole month once it is older than the retention.
- With Werbot Enterprise legal holds, a month stays until the hold is released when it overlaps the time window of an active hold, or when it has an event of the organization of the hold that happened in the window. The time of the event counts, not the time it was written: a query is written when Werbot has read the recording, a refused connection or command and a check of the agent's read-only credential with the next message of the gateway, and `secret.fetch` when its session ends (it counts as an event of the whole session). The job logs `audit retention: partition kept for a legal hold` (`internal/audit/retention.go:143`). When the holds cannot be read the job drops nothing and fails, and River runs it again. A Community build does the same with the holds that an Enterprise build left ([after a move back](organizations.md#legal-holds-after-a-move-back-to-community)).
- **On a shared installation the hold of one organization can keep the events of others longer than `WERBOT_AUDIT_RETENTION`**, because they share the monthly tables. It does not extend the retention of their plans: what a plan makes due is deleted in these months too.
- Setting, changing or releasing a hold waits while a month is dropped, normally for milliseconds. A month whose holds cannot be checked in time stays, and the next daily run tries again: the search for held events in it took more than 30 seconds, a hold was being set at that moment, or a lock was not free. The job then logs `audit retention: partition kept, it could not be checked or locked in time` and counts it in `werbot_audit_retention_kept_total{reason="timeout"}` or `{reason="busy"}` ([scaling.md](scaling.md#metrics)), apart from the months of a hold (`held`).
- The plan of an organization can keep less ([usage.md](usage.md#retention-by-plan)). The same job then deletes that organization's audit and query events by whole UTC days, the oldest first, also when `WERBOT_AUDIT_RETENTION` is empty. It deletes nothing of an organization whose plan the source does not confirm at that moment, and nothing from the start of one of the organization's legal hold windows on, nor from the first day on that has an event of the window which was written later. A sink that has not delivered such events gets `export.gap` too, written once per sink and stream in a run, before the first day goes.
- A month is dropped even when a sink has not delivered all of it. Then Werbot writes one `export.gap` audit event per sink and stream with `{sink_id, stream, from, to, count}` (`count` is an upper bound; disabled sinks count too). It goes only to the sink it names, whatever that sink's categories (OCSF 2004 Detection Finding), so each SIEM sees what it missed.
- [Reset](#reset) to a time older than the retention replays only the events still kept; the dropped months produce no new `export.gap`.
- The monthly tables are created at server start and by the daily `audit.partitions` job, from the current month through three months ahead. Without the table of the current month an audited change fails and rolls back instead of losing its audit event.
- Session recordings have their own retention per organization: **Settings → General → Session recordings** (`recording_retention`): **Keep recordings forever** on (the default) keeps them; off, set the number of days. A shorter [plan retention](usage.md#retention-by-plan) wins over this setting. The time counts from the end of the session, or from the finish of the recording when that came later. While a session goes on, or may go on because its gateway is [without a link](failure-modes.md#a-gateway-without-a-link-to-the-server), its recording stays. The daily `recording.retention` job deletes the older recordings, in the storage and in the database, and writes one `recording.retention` audit event `{count, before, held, failed}` per organization and page of up to 100 recordings (`before` is null when the organization keeps recordings forever). A recording with a later `retain_until` (set by an Enterprise WORM rule) is kept until then, even past the organization's retention; a recording under a legal hold is skipped (`held`; in a Community build every recording of an organization with an active hold that Enterprise left), and one whose hold check or storage delete fails is kept and tried again next run (`failed`, `werbot_recording_retention_skipped_total{reason}`). In the storage it deletes the exact object versions it wrote ([scaling.md](scaling.md#session-recordings)).
- A legal hold covers a recording when its window overlaps the time from the start of the session to its end, or to the finish of the recording when that came later: a gateway that lost its link sends the rest after the server ended the session with `gateway_lost`. A recording that is not finished has no end for a hold.
- The deletion of a recording begins with a mark in the database, and only while nobody sets, changes or releases a legal hold. A hold that is set before the mark keeps the recording. One that is set after it comes too late: it is stored at once, but the number of recordings that Werbot Enterprise answers does not count that recording. A recording with the mark takes no more parts from its gateway, which keeps them until the deletion is over.
- When a run is cut off in the middle of a recording, the next run asks for legal holds and for the retention again and finishes the deletion. If the recording has to stay now, its rest is kept. When parts are gone already, the session page says so, the integrity check fails with `chunk_missing`, and there is one `recording.incomplete` audit event. This happens 10 minutes after the mark at the earliest.

## Reset

**Move cursor** (`AuditSinkService.Reset{from}`) sends again every event written at or after `from`, in both streams. Events may arrive twice (deduplicate them). A `from` in the future moves the cursor to now and skips the backlog. A new sink starts at the moment it is created (its first event is its own `audit_sink.create`); use Reset to send it the history. **Send test** delivers one `audit.test` event without moving the cursor and without an audit event; the result shows the receiver's error.

## After a move to another PostgreSQL

The position of a sink is a transaction number of PostgreSQL, and another PostgreSQL cluster counts from the start again. At its start the server compares the stored numbers with the counter of the cluster. When the database has come from another cluster, for example as a restored dump, it lets the numbers go on above the stored ones before it writes an event, and logs `the audit export goes on from another counter of PostgreSQL`. The sinks go on where they stopped: first the events that were not delivered, then the new ones. You have nothing to do, also when PostgreSQL does not let Werbot read the number of its cluster.

For this change the server needs the tables of the events for a moment. When something holds them for longer than 15 seconds, for example a backup with `pg_dump`, the start ends with `order of the audit export` and `lock timeout`, and nothing has changed. The next start tries it again, so it succeeds when the backup is over.

Events that were written to the new cluster before this start, also all since the move when a server already ran there, can arrive twice. The server knows these events by their time, so the clock of the new database host must not be behind.

**If a server ran while its database was replaced**, the sinks can stop with `the database was replaced under the server: restart the server`. The server logs it once for each sink. Restart every server. Events that were written between the restore and this restart can be missing at the receiver, also when no sink shows the error. [Reset](#reset) every sink to the time of the restore to send them. Some events arrive twice.

## Failing sinks

- A failing sink keeps its events queued; nothing is lost unless [retention](#retention) deletes events the sink has not delivered, which writes `export.gap`. The sink shows its last error and the time it started failing.
- After one hour of failure each owner and admin gets one email `Audit export is failing: <sink>`, and the dashboard and the audit export page show a banner. A success ends the episode. "Failing" also means "has not caught up": the episode ends only when the sink delivers a batch of its last stream (queries when it has the `queries` or `tool_calls` category), so a catch-up that takes more than an hour after a short failure keeps the old episode and its alert.
- Metric `werbot_audit_sink_lag_seconds{sink}` ([scaling.md](scaling.md#metrics)): seconds since the sink's last run without an error, else since it was created, or the age of the first event that waits for the sink, if that is more. A run that finds nothing to send is one without an error too: while a [long transaction](#delivery-guarantees) holds the export back, only the waiting event shows it. The page shows the same value as **Lag**. Every replica reads it from the database at each scrape, so all replicas report the same current value for the enabled sinks; a deleted or disabled sink has no series, nor does a sink of a blocked organization. When that read fails (5-second limit) the scrape has no series of this metric.

## Upgrading from the beta

Migration `00400` moves the existing audit log into monthly tables: it copies the rows month by month, checks the count (`audit_event migration lost rows` stops the migration otherwise) and drops the old table. It locks `audit_event` for the copy, so stop every server replica first, as for every upgrade ([upgrading.md](upgrading.md#audit-export)).
