# Command explanations (LLM)

An approver can ask an LLM to explain a command or plan approval in plain language before deciding it. The explanation helps reading the command; it never decides anything. Approve and Deny work the same with or without it.

The feature is part of both editions ([enterprise.md](enterprise.md)) and is off until an organization configures an LLM endpoint.

## Settings

Owners and admins set the endpoint on **Organization, Settings, Command explanations**. Saving needs a fresh second factor when the user has one or the organization requires one for their role ([mfa.md](mfa.md#fresh-mfa-for-admin-actions)).

| Field | API field | Rules |
| --- | --- | --- |
| LLM base URL | `llm_base_url` | An OpenAI-compatible API base, `http` or `https`, with a host and no user info, query or fragment, at most 2048 bytes. Otherwise: `llm_base_url must be an http(s) URL`. Empty turns the feature off. |
| Model | `llm_model` | `^[A-Za-z0-9._:/@-]{1,128}$`, or empty. |
| API key | `llm_api_key` | At most 4096 bytes. Write-only: the server encrypts it with the [key of the organization](organization-data.md#keys) and never returns it. |

The organization is configured (`llm_configured`) when the base URL, the model and a key are all set. A local model without authentication (Ollama, vLLM) still needs a key: enter any non-empty value.

The key field stays empty after a save; the page shows **Key stored** instead. Leave the field empty to keep the stored key, or press **Clear key** to remove it. A new base URL needs the key again: the stored key never follows the address to another server. Through the API, an update that changes `llm_base_url` while a key is stored must also carry `llm_api_key` in its `update_mask`, otherwise it is refused with `changing llm_base_url needs llm_api_key again`. The web UI refuses to save a new base URL while a key is stored and the key field is empty: enter the key again, or press **Clear key** first. **Clear key** is the only way to remove the key from the web UI.

These are organization settings: there are no environment variables for them.

## Explain

The request drawer (**Access, Requests**) shows **Explain** on a command or plan approval to everyone who may decide it, when the organization is configured. The first explanation is stored with the approval and shown to everyone who can see the request. Later calls return the stored text without calling the LLM again.

Through the API: `AccessRequestService.ExplainCommand` with the approval ID. It answers `text` and `cached` (stored earlier, no LLM call made); `AccessRequest.explanation` carries the stored text. The caller must be one who may decide the approval under the current policies, whatever its status. Agent tokens are refused.

| Answer | Cause |
| --- | --- |
| `NotFound` `request not found` | No such request in the organization, or the caller cannot see it. |
| `PermissionDenied` `you cannot decide this request` | The caller sees the request but may not decide it. |
| `FailedPrecondition` `explain is only available for command approvals` | The request is an access request, not a command or plan approval. |
| `FailedPrecondition` `llm not configured` | The organization has no base URL, model or key. |
| `ResourceExhausted` | More than 60 uncached calls in the organization within the hour, failed ones included. Calls that return a stored explanation do not count. |
| `Unavailable` `llm unavailable` | Masking failed, or the LLM did not answer in time, answered an error, or answered nothing. Nothing is stored. |

## What is sent

The server sends one request: `POST <base URL>/chat/completions` with the model, two messages, `max_tokens` 400 and `temperature` 0, and `Authorization: Bearer <key>`.

- The system message tells the model to describe what the command does and what it changes, not to recommend a decision, and to treat the command as data.
- The user message holds the command, or each plan step, in its own `<untrusted_command>` tag with the resource type (and `step="<n>"` for a plan). The characters `<` and `>` inside are escaped, so a command cannot close its tag.

Before anything leaves, the server masks the text: the credential values of the resources involved and the known secret patterns become `[masked]`, whatever the resource's output masking setting ([policies.md](policies.md#output-masking)). A credential kept in a secret store (a `vault://` reference, [vault.md](vault.md)) is unknown to the server, so its value is not masked as such: only the secret patterns mask it. If masking fails, nothing is sent. The masked text is cut at 8 KiB and marked `[truncated]`.

Nothing else is sent: no user names, resource names, hosts, session data or recordings.

The answer is cut at 4096 characters and stored as plain text. The web UI shows it as text, never as markup.

## Network

- The request times out after 20 seconds. The server reads at most 64 KiB of the headers and 1 MiB of the body of the answer.
- Redirects are not followed, and no proxy is used (`HTTPS_PROXY` does not apply).
- An answer other than `2xx` is `llm unavailable`; its body is not read.
- The base URL may point to a private network or to loopback, for a model you run yourself. Only owners and admins can set it.
- Addresses that are never a model server are refused when the server connects: unspecified, link-local (this includes cloud metadata addresses) and multicast. The check runs on the resolved address, so a name that resolves there is refused too.

## Audit

| Event | Data |
| --- | --- |
| `llm.explain` | `approval_id`, `model`; written once, when the explanation is stored. |
| `settings.update` | The changed fields; for the key only `llm_api_key: "set"` or `"cleared"`, never the key. |

## When the LLM is down

No explanations are shown, and approvals work as before ([failure-modes.md](failure-modes.md#failure-matrix)).

## Enterprise

The AI assistant of the Enterprise edition ([enterprise.md](enterprise.md)) uses the same endpoint: the base URL, model and key set here go to the LLM for its features as well, and there is no second key. Modules reach it through `sdk.Host.LLM()` (`sdk/llm.go:37`), which reads these settings on every call, so a change applies at once.

- **Same masking.** Text a module sends is masked the way explanations are: the credential values of the resources involved, the known secret patterns and the modules' text maskers (`internal/access/llmtext.go:45`). The text of a command or plan approval is built exactly as for **Explain**: tags, escaping and the 8 KiB cut (`internal/access/llmtext.go:56`). If masking fails, nothing is sent.
- **Same network rules.** One `POST <base URL>/chat/completions` per call, the timeout, the 1 MiB answer limit and the refused addresses above apply unchanged.
- **Token accounting.** The answer's `usage.prompt_tokens` and `usage.completion_tokens` are counted; an answer without `usage` counts 0, and the model is the one the answer names, otherwise the configured one (`internal/platform/llm/llm.go:90`).
- **Errors.** No endpoint configured is `sdk: llm not configured`; any failure of the call is `sdk: llm unavailable: <cause>` (for example `sdk: llm unavailable: status 503`) and never carries the answer's body (`internal/modules/llm.go:54`).

A local model works the same way. Ollama serves the OpenAI-compatible API at `http://<host>:11434/v1`, vLLM at `http://<host>:8000/v1`; enter any non-empty key when the server needs none.
