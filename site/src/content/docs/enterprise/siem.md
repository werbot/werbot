---
title: SIEM sinks
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise adds five [audit export](/audit-export/) sink kinds that write straight into a SIEM: **Splunk HEC** (`splunk_hec`), **Elasticsearch** (`elastic`), **Microsoft Sentinel** (`sentinel`), **IBM QRadar** (`qradar`) and **Datadog** (`datadog`). They need a [license](/enterprise/license/) with the feature `siem`.

A SIEM sink works like a core sink: the same categories, cursor, retries, [Reset](/audit-export/#reset), failure alert and hash chain. Owners and admins add one on **Organization → Audit export**: pick the kind, fill its fields, and type the secret. The secret is write-only: it goes in the request, is stored sealed, and never appears in the config, the API, a log or `last_error`. Over the API, a SIEM sink sends its settings as the JSON object `config_json` and an empty `config`; a changed `config_json` needs the secret again.

## Kinds at a glance

| Kind | Formats | Batch | Time window | Secret |
| --- | --- | --- | --- | --- |
| `splunk_hec` | `ocsf`, `native` | 500 events, 1 MiB | none | HEC token (a GUID) |
| `elastic` | `ocsf`, `native` | 1000 events, 5 MiB | none | encoded API key |
| `sentinel` | `ocsf`, `native` | 500 events, 1 MiB | 48 hours | client secret, or none (federated) |
| `qradar` | `leef`, `native` | 500 events, 1 MiB | none | client certificate and key (PEM, optional) |
| `datadog` | `ocsf`, `native` | 1000 events, 4 MiB | 18 hours | API key (32 hex digits) |

Every HTTP kind speaks HTTPS only (TLS 1.2 or later), follows no redirect, uses no proxy and refuses link-local and multicast addresses, like the core sinks. A delivery counts as done only when the receiver accepted the whole batch (see each kind); otherwise the batch is retried from the same cursor position.

## Duplicates and deduplication

Delivery is at least once. A batch that is retried after a partial success (a failed acknowledgment, a later request of the batch refused, a timeout after the receiver stored the events) arrives again. Each kind carries the Werbot event id; deduplicate on it:

| Kind | Event id | Deduplication |
| --- | --- | --- |
| `splunk_hec` | indexed field `event_id` | `index=… sourcetype=ocsf:werbot \| dedup event_id` |
| `elastic` | `_id` and `event.id` | stored once per backing index; across a rollover, `collapse` on `event.id` |
| `sentinel` | column `EventId` | `WerbotAudit_CL \| summarize arg_max(TimeGenerated, *) by EventId, Part` |
| `qradar` | LEEF attribute `eventId` | group or filter on the custom property `eventId` |
| `datadog` | attribute `@werbot.event_id` | facet `@werbot.event_id` |

Elasticsearch example:

```json
GET logs-werbot.audit-default/_search
{ "query": { "match_all": {} }, "collapse": { "field": "event.id" } }
```

## Late events

Sentinel and Datadog accept events only within a time window from their timestamp (48 hours and 18 hours). An older event, for example after a long outage or a [Reset](/audit-export/#reset) into the past, is never dropped: it goes with the delivery time as its time, marked late, with the original time beside it:

- `sentinel`: columns `Late` (`true`) and `OriginalTime`.
- `datadog`: attribute `late: true` and `werbot.original_time` (RFC 3339).
- `splunk_hec`, `elastic` and `qradar` have no window: their events keep their own time.

The event body and the hash chain do not change. The counter `werbot_audit_sink_late_total{sink}` counts late events per sink ([scaling](/scaling/#metrics)).

## Splunk HEC

Create an HTTP Event Collector token in Splunk (**Settings → Data inputs → HTTP Event Collector**) and allow the index the token writes to.

- **URL**: the HEC base URL, for example `https://splunk.example.com:8088`. Werbot posts gzip batches to `/services/collector/event` (gzip bodies are not yet verified against a live Splunk).
- **Index**: empty uses the token's default index. **Source**: empty is `werbot`. **Sourcetype**: empty is `ocsf:werbot` for the `ocsf` format and `werbot:audit` for `native`.
- **Server CA (PEM)**: the HEC certificate's CA; empty uses the system roots.
- **Indexer acknowledgment**: with it, a batch counts as delivered only once the indexers acknowledge it. Werbot polls `/services/collector/ack` on the channel named by the sink ID and waits up to 5 minutes. Acknowledgment exists only on Splunk Enterprise: a Splunk Cloud URL with it is refused (`splunk cloud does not support indexer acknowledgment`). A batch whose acknowledgment fails or times out is sent again, so some events may arrive twice. **Send test** waits at most 60 seconds, so with acknowledgment it can report a timeout while the export still succeeds later. Set the PostgreSQL `idle_in_transaction_session_timeout` above 5 minutes 30 seconds (for example `10min`): a shorter value ends the export session during a long acknowledgment, and the batch is sent again.
- **HEC token**: the token, a GUID (`hec token must be a GUID`).

Each event has the indexed fields `event_id`, `org_id`, `category`, `action` and `class`. The `ocsf:werbot` sourcetype is what the Splunk OCSF-CIM add-on matches. Without the add-on, map the Werbot classes to CIM data models with event types and tags:

```ini
# eventtypes.conf
[werbot_user_management]
search = sourcetype="ocsf:werbot" class_uid=3007

[werbot_role_management]
search = sourcetype="ocsf:werbot" class_uid=3008

[werbot_ssh_activity]
search = sourcetype="ocsf:werbot" class_uid=4007

# tags.conf
[eventtype=werbot_user_management]
change = enabled
account = enabled

[eventtype=werbot_role_management]
change = enabled

[eventtype=werbot_ssh_activity]
network = enabled
session = enabled
```

User management (3007) maps to `Change` (`All_Changes.Account_Management`), role management (3008) to `Change`, SSH activity (4007) to `Network_Sessions`.

## Elasticsearch

Werbot writes into a data stream through the `_bulk` API, one `create` action per event with the event id as `_id`.

- **URL**: the Elasticsearch URL, `https`, without a query or fragment.
- **Data stream**: empty is `logs-werbot.audit-default`; any other must be `logs-<dataset>-<namespace>`, so the built-in `logs-*-*` template applies.
- **Server CA (PEM)**: the cluster's CA; empty uses the system roots.
- **API key**: the encoded key (sent as `Authorization: ApiKey <key>`). It needs only `create_doc` and `auto_configure` on `logs-werbot.*`:

```json
POST /_security/api_key
{
  "name": "werbot-audit",
  "role_descriptors": {
    "werbot_audit": { "index": [{ "names": ["logs-werbot.*"], "privileges": ["create_doc", "auto_configure"] }] }
  }
}
```

Each document has `@timestamp`, `event.id`, `event.action`, `event.kind`, `event.dataset`, and the body under `ocsf` (format `ocsf`) or `werbot` (format `native`). A batch counts as delivered when every item is created or already there (`409`). Items answered `429` or `5xx` are sent again within one delivery, up to 3 attempts in all; any other item error (a mapping error) fails the batch, which is retried until the template is fixed. `last_error` names only the error type, never the document.

## Microsoft Sentinel

Werbot sends rows to the Azure Monitor Logs Ingestion API: a custom table `WerbotAudit_CL` and a data collection rule (DCR) of kind `Direct`.

1. Deploy the template below into the resource group of the Log Analytics workspace that has Sentinel enabled. Its outputs are the sink's **endpoint** (`logsIngestionEndpoint`) and **DCR immutable ID** (`dcrImmutableId`).
2. Register an app in Microsoft Entra ID and give it the role **Monitoring Metrics Publisher** on the data collection rule.
3. Give the app a credential: a client secret (the default), or a federated credential (below).

Fields:

- **Logs ingestion endpoint**: `https://<name>.ingest.monitor.azure.com` (`.azure.us` for `usgov`, `.azure.cn` for `china`).
- **DCR immutable ID**: `dcr-` and 32 hex digits. **Stream**: empty is `Custom-WerbotAudit_CL`.
- **Tenant ID** and **Client ID**: the GUIDs of the directory and the app.
- **Auth**: `client_secret` (default) or `federated`. **Cloud**: `public` (default), `usgov` or `china`.
- **Client secret**: only for `client_secret`; a federated sink takes no secret (`federated auth takes no secret`).

The authentication of a stored sink cannot change from `client_secret` to `federated`: a changed config needs the secret again, and a federated sink takes none. To switch, delete the sink and create it again; the new sink starts at the current events, so use [Reset](/audit-export/#reset) to choose where it starts.

The body of an event goes in the string column `Event`, cut into parts of at most 30 000 bytes (columns `Part` and `Parts`), so it stays under the 64 KiB value limit. The Entra token is kept in memory until 5 minutes before it expires.

**Federated credential.** Werbot signs a short-lived assertion (5 minutes, ES256) and Entra exchanges it for a token, so no secret is stored. Add a federated credential to the app with:

- **Issuer**: the `WERBOT_PUBLIC_URL` of the server. Entra must reach it over HTTPS: `/.well-known/openid-configuration` and the keys at `/oauth/keys`.
- **Subject**: `module:audit_sink:<sink id>`. The sink form shows it once the sink is saved.
- **Audience**: `api://AzureADTokenExchange`, exactly.

Werbot signs other workload tokens with the same key and issuer, so the credential must name the exact subject of the sink: never trust the issuer alone. Entra documents RS256 for federated assertions; ES256 is not yet verified against a live tenant, so prefer `client_secret` until it is.

The template (`ee/siem/sentinel/deploy/werbot-audit-dcr.json`):

```json
{
  "$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
  "contentVersion": "1.0.0.0",
  "metadata": {
    "description": "Werbot audit export to Microsoft Sentinel: the custom table WerbotAudit_CL and a data collection rule of kind Direct for the Logs Ingestion API. Deploy into the resource group of the Log Analytics workspace; then grant the Werbot app registration the Monitoring Metrics Publisher role on the rule and use the outputs as the sink's endpoint and dcr_immutable_id."
  },
  "parameters": {
    "workspaceResourceId": {
      "type": "string",
      "metadata": { "description": "Resource ID of the Log Analytics workspace (Microsoft Sentinel enabled)." }
    },
    "location": {
      "type": "string",
      "defaultValue": "[resourceGroup().location]",
      "metadata": { "description": "Region of the data collection rule: the workspace's region." }
    },
    "dataCollectionRuleName": {
      "type": "string",
      "defaultValue": "werbot-audit",
      "metadata": { "description": "Name of the data collection rule." }
    }
  },
  "variables": {
    "workspaceName": "[last(split(parameters('workspaceResourceId'), '/'))]"
  },
  "resources": [
    {
      "type": "Microsoft.OperationalInsights/workspaces/tables",
      "apiVersion": "2022-10-01",
      "name": "[format('{0}/{1}', variables('workspaceName'), 'WerbotAudit_CL')]",
      "properties": {
        "schema": {
          "name": "WerbotAudit_CL",
          "columns": [
            { "name": "TimeGenerated", "type": "dateTime" },
            { "name": "EventId", "type": "string" },
            { "name": "OrgId", "type": "string" },
            { "name": "Category", "type": "string" },
            { "name": "Action", "type": "string" },
            { "name": "Class", "type": "string" },
            { "name": "Severity", "type": "int" },
            { "name": "Late", "type": "boolean" },
            { "name": "OriginalTime", "type": "dateTime" },
            { "name": "Part", "type": "int" },
            { "name": "Parts", "type": "int" },
            { "name": "Event", "type": "string" }
          ]
        }
      }
    },
    {
      "type": "Microsoft.Insights/dataCollectionRules",
      "apiVersion": "2023-03-11",
      "name": "[parameters('dataCollectionRuleName')]",
      "location": "[parameters('location')]",
      "kind": "Direct",
      "dependsOn": [
        "[resourceId('Microsoft.OperationalInsights/workspaces/tables', variables('workspaceName'), 'WerbotAudit_CL')]"
      ],
      "properties": {
        "streamDeclarations": {
          "Custom-WerbotAudit_CL": {
            "columns": [
              { "name": "TimeGenerated", "type": "datetime" },
              { "name": "EventId", "type": "string" },
              { "name": "OrgId", "type": "string" },
              { "name": "Category", "type": "string" },
              { "name": "Action", "type": "string" },
              { "name": "Class", "type": "string" },
              { "name": "Severity", "type": "int" },
              { "name": "Late", "type": "boolean" },
              { "name": "OriginalTime", "type": "datetime" },
              { "name": "Part", "type": "int" },
              { "name": "Parts", "type": "int" },
              { "name": "Event", "type": "string" }
            ]
          }
        },
        "destinations": {
          "logAnalytics": [
            { "workspaceResourceId": "[parameters('workspaceResourceId')]", "name": "workspace" }
          ]
        },
        "dataFlows": [
          {
            "streams": ["Custom-WerbotAudit_CL"],
            "destinations": ["workspace"],
            "transformKql": "source",
            "outputStream": "Custom-WerbotAudit_CL"
          }
        ]
      }
    }
  ],
  "outputs": {
    "dcrImmutableId": {
      "type": "string",
      "value": "[reference(resourceId('Microsoft.Insights/dataCollectionRules', parameters('dataCollectionRuleName')), '2023-03-11').immutableId]"
    },
    "logsIngestionEndpoint": {
      "type": "string",
      "value": "[reference(resourceId('Microsoft.Insights/dataCollectionRules', parameters('dataCollectionRuleName')), '2023-03-11').endpoints.logsIngestion]"
    }
  }
}
```

## IBM QRadar

Werbot sends LEEF 2.0 events over TLS syslog (RFC 5425 framing) to an on-premises QRadar. Plain TCP or UDP is not offered (`qradar requires TLS`).

1. Add a log source of type **Universal LEEF** with the protocol **TLS Syslog** (port 6514 by default). To require a client certificate, configure the listener with the CA that signed the certificate you give Werbot.
2. Import the QID map `deploy/qradar/werbot-qidmap.csv` of the Werbot repository in the **DSM Editor**, so each event maps to a QID. The LEEF event id is `<class_uid>-<activity_id>`, a finite set that the map covers in full.

Fields: **Address** (`host[:port]`), **Max frame size** (empty or 0 is 8192 bytes; otherwise at least 480, the RFC 5424 minimum, with no upper limit; a longer event is cut), **Server CA (PEM)** of the listener (empty: the system roots), and, as the secret, the optional **Client cert and key (PEM)**: the certificate and its key in one PEM.

The `leef` format carries `devTime`, `cat`, `sev`, `eventId` (the Werbot event id), `action`, `orgId`, `usrName`, `src`, the target and the session; `native` sends the Werbot JSON event instead. A batch counts as delivered once it is written to the TLS connection: syslog has no acknowledgment.

## Datadog

Werbot posts gzip batches to the Logs API v2 of the organization's site (`https://http-intake.logs.<site>/api/v2/logs`).

- **Site**: `datadoghq.com`, `us3.datadoghq.com`, `us5.datadoghq.com`, `ap1.datadoghq.com`, `ap2.datadoghq.com`, `uk1.datadoghq.com`, `datadoghq.eu`, `ddog-gov.com` or `us2.ddog-gov.com`.
- **Service**: empty is `werbot`, at most 100 characters.
- **Tags**: comma-separated, at most 32, each `^[a-z][a-z0-9_:./-]{0,199}$` (`env:prod`).
- **API key**: a Datadog API key (not an application key), 32 hex digits. The key shape is not yet verified against a live account.

Each entry has `ddsource: werbot`, `service`, `hostname`, `ddtags`, `message` (the action), `timestamp`, `status` (`info`, `warn` or `error` from the severity), `werbot.event_id`, `werbot.org_id`, `werbot.category`, `werbot.class`, and the body under `ocsf` (format `ocsf`) or `werbot.event` (format `native`). An entry over 1 MB is split into parts of the body with `werbot.part` and `werbot.parts`. A batch may take several requests; if a later one is refused, the whole batch is sent again and the entries of the earlier requests arrive twice.

## License

- Without the feature `siem`, the SIEM kinds are hidden in the form, and creating, changing, resetting or testing a SIEM sink answers `feature not licensed`. Deleting one still works. Existing SIEM sinks stop with `feature not licensed`; their cursor stays, and they catch up without loss once the license has the feature again.
- With an expired license, SIEM sinks keep delivering. An admin may disable a sink (an update that only turns it off) or delete it; nothing else changes until the license is renewed: create, any other update and reset answer `license expired`. The sink form is read-only; **Disable** and **Delete sink** are in the sink's row menu.
- A server without the SIEM kinds (the community edition) lists a SIEM sink with `unknown sink kind` and leaves its cursor where it is.

## Not supported

- The legacy Azure Monitor HTTP Data Collector API: only the Logs Ingestion API.
- Indexer acknowledgment on Splunk Cloud.
- QRadar on Cloud (SaaS) and QRadar over plain TCP or UDP syslog.
- Vendor content packs (a Sentinel solution, a Splunk add-on, an Elastic integration, a Datadog OCSF pipeline): use the fields above.
