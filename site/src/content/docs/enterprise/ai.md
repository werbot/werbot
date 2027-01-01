---
title: AI assistant
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise can use your organization's own LLM to help people who review access: it summarizes ended sessions, explains the risk of an access request, drafts custom Cedar policies from a description and searches the audit log from a question. The LLM never decides access. A risk explanation can only raise the score shown to an approver, a draft becomes a policy only when a person applies it, and an audit search runs with the asker's rights. The assistant needs a [license](/enterprise/license/) with the feature `ai_assistant` and an LLM endpoint in the organization settings.

## Turning it on

1. In **Settings, Organization**, set the LLM base URL, model and key ([command explanations](/llm/#settings)). Any OpenAI-compatible chat completions API works, including a model on your own hardware. Ollama serves it at `http://<host>:11434/v1` and vLLM at `http://<host>:8000/v1`; enter any non-empty key when the server needs none.
2. Owners and admins open **Settings, AI assistant**. The **Settings** tab sets the daily token limit, turns session summaries and LLM risk explanations on, and tunes the risk score. Saving asks for your second factor again and is audited as `ai.settings.set` with the limit and the two switches.
3. To summarize sessions automatically, add rules on the **Summary rules** tab.

Without an LLM endpoint the tab shows a notice with a link to the settings. Risk scores need no LLM: the score and the auto-approval condition work as soon as the license has the feature.

## What is sent to the LLM

Only text built for the feature leaves the server, and only after masking. The credential values of the resources involved, the known secret patterns and the text maskers of the modules (for example [PII masking](/enterprise/pii/)) become `[masked]` or `[pii:<kind>]` first. If masking fails, nothing is sent. Text from users and sessions goes inside tags with `<` and `>` escaped, and the prompt tells the model never to follow instructions found inside them.

| Feature | Sent |
| --- | --- |
| Session summary | The structured events of the session: its command, its query log events (database queries and MCP `tool_call` events) and the audit events that target it. At most 5000 events, each line cut at 2048 bytes, all of it at most 256 KiB; when there are more, the first and the last part with a note of how many events were left out. Never the terminal output (PTY). A session with only service events (recording, observe, terminate), such as an interactive terminal without a command, is not summarized and sends nothing. |
| Risk explanation | The deterministic score and its factors, the approval text of a command or plan (escaped as for [command explanations](/llm/#what-is-sent)) and the request's reason. |
| Policy from text | The administrator's description (at most 4000 characters) and the Cedar schema of custom policies. |
| Audit search | The question (at most 1000 characters) and the current time. No audit event is sent: the model only builds the filter. |

Prompts, questions, request and session text and answers are never written to the audit log, the server log or metric labels.

## Token budget

Every LLM call of the assistant is paid from the organization's **daily token limit**: 200,000 tokens per UTC day by default, from 0 to 100,000,000. `0` turns all assistant LLM calls off; risk scores keep working. **Used today** shows the tokens spent since midnight UTC. Before a call the server reserves an estimate (a quarter of the bytes sent, rounded up, plus the most tokens the answer may use) and refuses the call with `ai daily token limit reached` when the reserve does not fit. After the call it charges the tokens the endpoint reports. The budget is approximate: a model whose tokenizer counts more tokens than the estimate can go past the limit by the estimate error of the last call of the day. The budget is the only limit on assistant calls: they do not count against the 60 command explanations an hour.

## Session summaries

With **Summarize ended sessions by rule** on, a session that a summary rule matches is summarized two minutes after it ends, so that its query events have arrived. A rule names who (all users, all agents, chosen users and teams; at least one) and which resources (chosen resources, or one to eight label pairs that a resource must all have). An agent's session matches **All agents** and the rules of its sponsor, never **All users**. An organization has at most 50 rules; a rule name is lowercase letters, digits and hyphens. Creating, changing and deleting a rule ask for your second factor again and are audited as `ai.summary_rule.create`, `ai.summary_rule.update` and `ai.summary_rule.delete` with the rule's id and name.

Owners and admins see the summary in the **Summary** panel of the session page, or press **Summarize** there to summarize any ended session at once, whatever the rules and settings. The panel marks a summary made from the start and end of a long session, and one that may lack events: they had not all arrived yet, or the gateway did not report the end of the session or could not keep its recording. The answer is shown as plain text. A summary is audited as `ai.summary` with the session, the model, the tokens and whether the input was cut.

A summary job that fails is tried again, three times in all. No LLM endpoint, an exhausted budget and a session without structured events end it without a retry. **Summarize** answers `summaries are only for ended sessions` for a running session and `session has no structured events` for a session with nothing to summarize.

While the organization is suspended or waits for its deletion, nothing is sent to the LLM. A summary that was due waits, the server looks again every hour, and it is made after the organization is resumed or restored. Stored summaries and explanations can be read.

## Risk score

Every new approval (an access request, a command or a plan) gets a deterministic risk score from 0 to 100, computed from facts without the LLM. The score is stored with the approval and never changes afterwards; the request drawer shows it as a **Risk** badge, red from 70.

| Factor | Points |
| --- | --- |
| Riskiest command class of a command or plan approval (the highest one, not the sum) | destructive 40, privilege 35, secrets 35, opaque 25, egress 20, write 15, read 0 |
| Production resource: a label of **Production labels** | 25 |
| Outside working hours: the request time in the configured time zone, before the start, from the end on, or not on a working day | 15 |
| Denied sessions of the requester in the 24 hours before the request | 5 each, at most 20 |
| Break-glass request | 30 |
| Run of an agent | 15 |

The sum is capped at 100. **Production labels** default to `env` with the values `prod` and `production`, at most 8 keys with at most 8 values each. Working hours default to 08:00–20:00 UTC, Monday to Friday; the time zone is an IANA name. The end may be `24:00`, the end of the day, so 00:00–24:00 on every day leaves no minute outside working hours.

### Auto-approval by risk

An approval policy of mode `manual` can carry the condition `context.risk < 30`: a request whose score is below 30 is then approved at once, as if the policy were `auto` ([auto-approval conditions](/jit/#auto-approval-conditions)). The condition is decided once, when the request is created, and never reads the LLM.

- **Fail-closed.** Without the feature in the license there is no `risk`, and a condition that reads it is false: requests stay manual. The same holds when the score cannot be computed in time.
- **A constant condition.** A condition that does not read `context`, such as `true`, approves like `mode = auto`, with or without a license. Only owners and admins with a fresh second factor can set one.
- **Order.** The score is computed after the request's input is checked, so a request that policy matching refuses later has still been scored.
- **Latency.** A command or plan approval waits at most 2 seconds longer for the score; the gateway waits for an approver anyway.

### Risk explanation

Anyone who may decide the request, and owners and admins, can press **Explain risk** in the request drawer. The panel lists the factors with their points and, when **Explain approval risk with the LLM** is on, asks the LLM to explain the risk. The model may raise the score shown in the panel when the request's content holds a concrete risk the factors do not cover; it can never lower it, and it never changes the stored risk, the condition or the decision. The panel marks a raised score. The first explanation is stored and shown again without another LLM call. It is audited as `ai.risk.raise` (the approval, the score before and after, the model) when the model raised the score, else as `ai.risk.explain`.

With the LLM switch off, the panel shows only the factors. When the LLM fails or answers something that is not a score from 0 to 100 with a short explanation, it shows the factors and the reason (`llm unavailable`, `llm not configured`, `ai daily token limit reached`, `assistant returned an invalid response`); nothing is stored.

## Policy from text

On the **Policy from text** tab an owner or admin describes a policy in words. The LLM answers a custom Cedar policy with a short note; Werbot checks it as it checks any [custom policy](/policies/#custom-cedar) and shows the code as plain text with the result of the check. Nothing is applied: the draft is stored and audited as `ai.policy.draft` with the model and whether it is valid. With the feature `policy_simulation` the tab also shows **Simulate 30 days**: it simulates the draft over the last 30 days ([policy simulation](/enterprise/policy-simulation/)) and shows which recorded decisions would become allowed or denied. Without that feature the button is not shown.

**Apply** opens a dialog for the policy's name and whether it is enabled, and turns a valid draft into a custom policy exactly as drafted, once, after your second factor. When the license has `policy_simulation`, the tab enables **Apply** only after **Simulate 30 days**; without it a valid draft can be applied at once. The server itself does not require a simulation: it checks only that the draft is valid and not yet applied (`policy draft is invalid`, `policy draft already applied`). The policy is created as yours and audited as `custom_policy.create`, together with `ai.policy.apply` naming the draft, the new policy and the draft's author.

A valid draft can still widen access. Read the code and the simulation before you apply it: the check proves only that the policy is well formed, not that it does what you asked.

## Audit search

On the **Audit search** tab an owner or admin asks a question about the audit log. The LLM turns it into a filter: an action (exact, or a prefix such as `access.request`), an actor (a member's login or email; with [PII masking](/enterprise/pii/) on, an email in the question is masked before the LLM sees it, so name members by login), a target type and id, and a time window (the last 7 days when the question names none, at most 400 days back). Werbot checks the filter, shows it, and lists at most 50 matching events of the organization, newest first, with your rights; each links to the event in the audit log. An answer that is not a valid filter is refused with `assistant could not build a valid filter`. A search is audited as `ai.audit.search` with the filter and the number of events found.

While the organization is suspended or waits for its deletion, the audit search is closed, because it spends tokens.

## Stored data

Summaries, risk explanations, policy drafts and the daily token usage follow the audit retention (`WERBOT_AUDIT_RETENTION`, or less where the [plan of the organization](/usage/#retention-by-plan) keeps less): once a day the `ai.retention` job deletes, in every organization that does not wait for its deletion, the summaries and risk explanations made before the retention window, the drafts created or last applied before it, and the token usage of the days before it. With no retention set they are kept until the organization is deleted. The job also runs after the license expired; without the feature it does not run. A risk explanation is also deleted with its approval.

## When the LLM is down

The assistant only adds information. Without the LLM, or with the budget spent, every decision is made exactly as before: risk scores and auto-approval conditions work, approvals wait for their approvers, and sessions open and close. Only the summary, the explanation, the draft and the search are missing, with the reason in the panel or a message.

## License

| License | Behaviour |
| --- | --- |
| Without `ai_assistant` | Requests carry no `risk`, so conditions on it are false and approvals are manual. Nothing is summarized. The assistant's calls are refused with `feature not licensed`. |
| Expired | Risk scores, risk explanations, summaries, drafts and searches keep working. Summary rules cannot be created or changed and drafts cannot be applied (`license expired`). Settings can only be narrowed: a feature turned off or a lower daily limit. Rules can be deleted. |

## Metrics and API

`werbot_ee_ai_requests_total{feature, result}` counts the LLM calls by feature (`summary`, `risk`, `draft`, `search`) and result (`ok`, `budget`, `not_configured`, `error`); `werbot_ee_ai_tokens_total{feature}` counts the tokens charged. The API is `werbot.ee.v1.AIService`.
