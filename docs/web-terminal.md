# Web terminal, live view and terminate

Three features of the web UI work on terminal sessions:

- **Web terminal**: open a shell on a resource in the browser, with no SSH client.
- **Live view**: watch a running terminal session, read-only.
- **Terminate**: end a running session at once.

All three go through the gateway, like SSH. The browser never reaches a target and never sees a credential.

## Web terminal

Press **Open terminal** on a resource (Resources page or Dashboard). The page opens an xterm terminal on `/api/terminal` and connects it to a shell on the resource.

- **Resources.** Resources with an interactive shell: SSH and telnet.
- **Access.** The gateway decides exactly as it does for an SSH connection: bindings, network, country and schedule rules, locks and [terminal rules](policies.md#command-console). A terminal rule in `console` mode opens the shell as a checked command console; `deny` refuses it. An unknown resource and a resource you may not use look the same: close code `4003`.
- **Recording.** The session is recorded and verified like an SSH terminal. The session list and the audit event `session.start` show `front: web`.
- **Client IP.** Rules and the audit log use the IP address of the browser, not the address of a proxy.
- **Window.** The page sends its size (`cols` 1 to 500, `rows` 1 to 200) when it opens and again when the window changes.
- **Who.** People only. An agent token and an agent profile never get a web terminal ([agents.md](agents.md)).
- **Browsers.** A current Chrome, Edge, Firefox or Safari. The UI sends `Content-Security-Policy: default-src 'self'` without a `connect-src` rule. Same-origin `ws:` and `wss:` connections are allowed by browsers that implement CSP level 3 (current releases of the browsers above); an older Safari may refuse them. Playwright tests cover Chromium only.
- **No clipboard mode.** The terminal has no file transfer and no special clipboard channel. Copy and paste with the menu of the browser, or with Cmd+C and Cmd+V on macOS. On Linux and Windows, paste with Ctrl+Shift+V or Shift+Insert: Ctrl+C and Ctrl+V go to the program as keys. A long paste goes to the server in parts of 32 KiB; the program gets it as one paste. Pasted text is sent without control codes, except tabs and line ends.

## Live view

Press **Watch** on a running terminal session in the Sessions list. The page opens `/api/sessions/<id>/live`.

- **Who.** Owners and admins watch any terminal session of the organization. A member watches only their own.
- **Read-only.** The observer sees the window size and the output. Everything the observer types is dropped: it never reaches the shell of the observed session.
- **No history.** The view starts empty. A full-screen program (`vim`, `top`) looks broken until it redraws. Press `Ctrl+L` in the observed terminal, or open the [recording](scaling.md#session-recordings) replay for the past.
- **Support.** A person with [support access](support-access.md) watches only after an owner's approval, not with an emergency access. The view closes when the access ends.
- **Silent.** The observed user gets no notice that someone watches. Each watch is audited as `session.observe` with the id of the session and the observer.
- **Limit.** Up to 16 observers per session; the 17th gets close code `4008`. A slow observer loses output; the session itself never waits for it.
- **Not live.** A session that has ended, is not a terminal (`exec`, `stream`, `datagram`), or that you may not see gives `4004`.

## Terminate

Press **Terminate** on the live page, on the page of the session or in the session list, and give a reason. It works for every session that runs, also for forwards and database sessions.

- **Who.** Owners and admins end any session of the organization. A member ends only their own. Agent tokens cannot.
- **Reason.** 1 to 256 characters. It is stored with the audit event `session.terminate`. The user of the session sees only `Session closed: terminated`; the reason is never shown to them.
- **Speed.** The session ends within 2 seconds, on any replica: the request reaches the gateway instance that serves the session through PostgreSQL `NOTIFY`.
- **How.** The gateway cuts the session like a lock or an idle timeout: an SSH client exits with status 255, the end reason is `terminated` and the recording closes.
- **Answer.** `TerminateSession` waits up to 3 seconds for the gateway. `TERMINATE_OUTCOME_ENDED`: the gateway has ended the session. `TERMINATE_OUTCOME_PENDING`: the request is stored, the session shows **End requested** (`end_requested` in the API) until it is over, but the gateway has not confirmed the end, for example because it has no link to the server. When the gateway was silent for 45 seconds, the answer comes at once.
- **Lost signal.** The gateway gets a pending termination again with every heartbeat (every 15 seconds) and when its tunnel reconnects, until it has ended the session. This writes no further events.
- **Already ended.** Terminating an ended session fails with `session already ended`. A session that ended with `gateway_lost` takes the request while its gateway is away ([failure-modes.md](failure-modes.md#a-gateway-without-a-link-to-the-server)).

## Moderation

With the Enterprise module of moderated sessions, a session under a moderation rule waits for its moderators ([gateway.md](gateway.md#session-gates)). A moderator joins in the browser:

1. `SessionService.ModerateSession` with the session id needs a fresh MFA and returns a moderate ticket. It answers `session is not moderated` when no module governs the session, `you cannot moderate this session` when the module refuses the caller, and `moderation unavailable, try again later` when the check fails. Your own session, an agent token and a session that is not a live terminal or stream are refused.
2. The page opens `/api/sessions/<id>/moderate?ticket=<ticket>` within 30 seconds, in the same browser session. A ticket that is not a UUID gets `400` before the upgrade; an unknown, spent or expired ticket, or one of another user, closes with `4004`. Any replica serves the WebSocket: the ticket is readdressed to the replica that holds it.

The moderator's browser sends commands as text messages, one JSON object each:

```json
{"type": "pause", "reason": "check the query"}
```

`type` is `pause`, `resume` or `terminate`; `reason` is optional, at most 256 characters. A message over 1 KiB, with another key, a repeated key, a value that is not a string or anything after the object is dropped; the connection stays open. The server sends moderation events as text messages: `{"type": "moderation", "event": ..., "user": ..., "moderators": ..., "state": ..., "reason": ...}`. `event` is `state` (sent first), `joined`, `left`, `waiting`, `started`, `paused` or `resumed`; `state` is `waiting`, `running` or `paused`; `user` is the moderator's login and `moderators` the number present. A terminal session also sends its window and output as on the live view; a database session sends its query log lines. The stream closes with `1000` when the session ends, `4004` for a session that is not gated, ended or your own, and `4008` when the session already has 16 moderators.

## Close codes

The WebSocket closes with one of these codes and a short reason:

| Code | Reason | Meaning |
| --- | --- | --- |
| `1000` | `closed` | Normal end: the session ended or the browser left. |
| `4001` | `mfa_required` | An [MFA rule](mfa.md#mfa-rules) covers the resource and the browser session has no fresh enough factor, or the terminal was opened with a Bearer token. The UI asks for a step-up and opens the terminal again. |
| `4003` | `denied` | No access, or the resource is unknown. |
| `4003` | `support_access` | Live view: your [support access](support-access.md) ended. A web terminal whose access ran out prints `Session closed: support access ended` and closes with `1000`. |
| `4004` | `not_found` | Live view: the session is unknown, ended, not a terminal or not visible to you. Moderation: the ticket is unknown, spent, expired or not yours. |
| `4008` | `limit` | A replica holds 1000 streams, or the session has 16 observers (16 moderators for moderation). |
| `4008` | `user_limit` | You hold 250 streams on this replica, or as many sessions on the gateway as one user may have ([500 by default](gateway.md#readiness-shutdown-and-limits)). Close some of them and connect again. |
| `1011` | `error` | The stream failed: the gateway did not open it within 10 seconds, a replica died or is starting or stopping, or the connection was lost. |
| `1011` | `input_blocked` | Web terminal: the program did not take its input for about a minute, so the server could not read the answers of the browser. |
| `1011` | `installation_unconfirmed` | The server waits until its operator [confirms the installation](failure-modes.md#confirm-the-installation). Live view and moderation close with it too. |
| `1011` | `Gateway is unavailable` | The resource exists but its pool has no online instance. |
| `1009` | | A browser message was larger than 64 KiB. |

Before the upgrade the server answers plain HTTP: `403` when `Origin` is not the origin of `WERBOT_WEB_URL` or the principal is an agent, `401` without a session, `400` for a window outside the bounds.

## Limits

- 1000 streams per server replica, counting browser connections and bridges to other replicas. One person holds at most 250 of them on a replica, in all their organizations together: terminals, live views, moderation and relayed SSH connections. Agents use the limit of their sponsor. A stream that two replicas join takes a place on each.
- The gauge `werbot_relay_streams{kind="web"}` shows the browser streams and their bridges a replica holds now, `kind="ssh"` the relayed SSH connections that share the limit; `werbot_relay_rejected_total{reason}` counts refused ones ([scaling.md](scaling.md#metrics)).
- Replicas reach each other on `WERBOT_INTERNAL_ADDR` (mTLS, default `:8444`). Each replica publishes `WERBOT_INTERNAL_URL` for the others to dial. The network between replicas must allow it ([scaling.md](scaling.md#internal-listener)).
- A ticket is single use, valid for 30 seconds, and tied to the organization and the gateway instance.
- **Input that the program does not read.** At most 256 KiB of it are on the way; the rest of a long paste waits in the browser tab and follows in order. An SSH target takes about 2 MiB more before its program reads; only what comes after that waits in the tab. The output goes on and the terminal stays open. After two seconds without progress the page says that the input waits. This needs a gateway 1.3 or newer. After an update of the server, reload tabs that were open.
- **Ctrl+C while input waits.** Ctrl+C on the keyboard goes out at once and drops the input that still waits in the tab. The page then says that a part of the input was not sent: lines that were sent may have run or may still run when the program reads again. Ctrl+C may not reach a program that reads no input while much input is in front of it, as in ordinary SSH.
- Another WebSocket client gets the reports of taken input as text messages, `{"type": "taken", "bytes": ...}`; the first one has `0`. A client that sends more than 320 KiB ahead of them is not read until the program catches up; when that takes longer than 25 to 55 seconds, the connection closes with `input_blocked`.
- **Leaving the page.** The session ends within a few seconds after its page is closed, also when its program reads no input, or when it is paused or waits for an approval or a moderator. Input that it has not taken by then is dropped. This needs a gateway 1.3 or newer.
- A closed browser frees its stream within a few seconds. A browser that vanished without closing the connection, for example after a power loss, frees it within a minute.
- The browser connection is pinged every 30 seconds, and an answer may take 25 seconds; the load balancer must keep idle WebSockets longer ([scaling.md](scaling.md#websocket-streams)). A browser so slow that the ping cannot leave within 5 seconds, because output waits in front of it, is dropped too.
- One UI origin: `Origin` must equal `WERBOT_WEB_URL` ([web.md](web.md#websocket)).
- When a server replica that carries a stream dies, the stream and its web session end. SSH sessions are not affected ([failure-modes.md](failure-modes.md)).
