---
title: Chat approvals
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise posts approvals to Slack, Microsoft Teams and Telegram with **Approve** and **Deny** buttons. It needs a [license](/enterprise/license/) with the feature `chatops`. A press is a vote with `via` set to the chat (`slack`, `teams`, `telegram`), audited like a vote on **Requests**.

## Security model

- **Explicit sign-in only.** A button counts only for a person who linked the chat account on **Profile, Linked accounts** by signing in at the provider (Sign in with Slack, Microsoft Entra, Telegram Login). Werbot never matches a chat account by its email or display name. The sign-in must end within 10 minutes, for the member who started it, and starting it asks for your second factor again if you have one.
- **Conditions of a press.** A press votes only when all of these hold:
  - the account is linked to an enabled member of the request's organization;
  - `chat_approve` is on for **every** `manual` policy that governs the request; one policy without it, or no matching `manual` policy, refuses the vote, a deny of an owner or admin included. A plan needs it for the command of every step;
  - the vote passes every check of a vote on **Requests** ([votes and approval rules](/jit/#votes-and-approval-rules)): who may decide the current step, no self-approval, `four_eyes`, the approval rule.

  Otherwise the message carries only a link to the request on **Requests**. A person votes once per request, so whoever approved in a chat cannot deny the same request later.
- **No MFA on a chat vote.** A chat vote skips the fresh MFA that **Requests** asks for on approve and deny. Whoever controls the chat account can vote. Keep `chat_approve` off for the policies of critical resources, and turn it on only where the chat's own sign-in (SSO, device policy) is trusted. Owners and admins turn it on in the policy form on **Policies, Approval policies**; it asks for a confirmation, and saving needs fresh MFA.
- **Secrets are write only.** Bot tokens, app tokens and client secrets are stored sealed with the [key of the organization](/organization-data/#keys). The page shows only **Secret stored**; the API never returns them, and the audit events name no secret.
- **One account per person and provider.** An account linked to another member is refused (`That account is already linked to another user.`). **Unlink** removes the link; owners and admins can remove the link of another member through the API.

Approvers added to a step after the request was created (for example by a module) get the email only, no chat button.

Many requests of one person become a summary in the chat ([chat approvals](/jit/#chat-approvals)). Requests in a summary have no buttons in the chat: decide them on **Requests**.

## Linked accounts

Every member opens **Profile, Linked accounts**. The page lists the linked accounts and the providers that can be linked now: a chat whose channel is set up and enabled, and PagerDuty when its [account links](/enterprise/oncall/#account-links) are set up. **Link** in the row menu sends you to the provider's sign-in, which returns you to the page. A refusal returns as an error message:

| Code | Meaning |
| --- | --- |
| `state` | The sign-in expired, was used already or was started by another session. Start again. |
| `denied` | You refused the sign-in at the provider. |
| `exchange` | Werbot could not finish the sign-in with the provider. |
| `token` | The provider's ID token failed a check. |
| `workspace` | The account belongs to another Slack workspace, Microsoft tenant or PagerDuty account than the one set up. |
| `conflict` | The account is linked to another member. |

Links are audited as `account_link.create` and `account_link.delete`. The API is `werbot.ee.v1.AccountLinkService` (`ListLinks`, `StartLink`, `DeleteLink`).

## Channel settings

Owners and admins open **Settings, Chat integrations** and pick Slack, Microsoft Teams or Telegram. Each tab has:

- **Send messages**: off keeps the settings but sends nothing.
- the configuration fields of the chat, then the secrets. Leave every secret empty to keep the stored ones; a new secret needs all secrets of the chat.
- **Shared channel ID** (optional): break-glass and dangerous agent actions go there too.
- **Save** (asks for your second factor again), **Send test** and **Delete**.
- **URLs to register**: the URLs to paste into the provider's app, built from the Werbot web URL.

**Send test** posts a test message to the shared channel and to your own linked account; with neither, it asks you to link your account first. Changes are audited as `channel.set` and `channel.delete`. The API is `werbot.ee.v1.ChannelService` (`GetChannel`, `SetChannel`, `DeleteChannel`, `TestChannel`).

When the license expires, the settings become read only. Messages, buttons and account links keep working. With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. A channel can still be turned off (**Turn off**, audited as `channel.set` with `enabled: false`) or deleted; any other `SetChannel` is refused with `license expired`.

## Slack

Create a Slack app for your workspace with:

- **Socket Mode** on, and an app-level token (`xapp-…`) with the scope `connections:write`. Werbot opens the connection; Slack needs no inbound URL.
- the bot scope `chat:write`, and the bot token (`xoxb-…`) of the installed app;
- **Interactivity** on, and the **Messages** tab of **App Home** on, so the bot can write to people;
- **Sign in with Slack** with the scopes `openid` and `profile`, and the **Sign-in redirect URL** of the Slack tab as its redirect URL.

Fill in **Team ID** (`T…`), **App ID** (`A…`), **Client ID**, **Bot token**, **App-level token** and **Client secret**. A button counts only from the configured team and app, and a Slack sign-in only for the configured team.

One Werbot replica holds the Socket Mode connection. When it stops, another replica takes it over.

## Microsoft Teams

1. Create an **Azure Bot** of type **Single Tenant**, with a client secret of its app registration.
2. Set its messaging endpoint to the **Messaging endpoint** of the Teams tab (`https://<web>/api/ee/teams/messages`) and turn on its Microsoft Teams channel.
3. On the app registration (Entra ID), add the **Sign-in redirect URL** of the Teams tab as a Web redirect URI.
4. Install the bot's Teams app for the people who approve. Teams refuses messages to a person without the app (`403`), and Werbot skips that person.

Fill in **App ID**, **Bot tenant ID** (the tenant of the bot), **Allowed tenant IDs** (1 to 20 tenant IDs, comma-separated) and **Client secret**. **Service URL** stays empty unless Microsoft gives you another one; it must be `https`. Werbot refuses calls whose Bot Connector token fails its checks (`401`) and tenants outside the list (`403`), before any vote.

## Telegram

1. Create a bot with BotFather and copy its token.
2. Set up Telegram Login for the bot and add the **Sign-in redirect URL** of the Telegram tab to its allowed URLs. Its ID tokens must be signed with `RS256`, the default.
3. Fill in **Bot token**, **Login client secret** and **Login client ID (bot ID)**: the digits before `:` in the bot token.

**Mode**:

- **Polling** (default): one Werbot replica asks Telegram for button presses. Werbot needs no inbound URL.
- **Webhook**: Telegram calls the **Webhook URL** of the tab (`https://<web>/api/ee/telegram/webhook/<organization id>`) with a secret Werbot sets. The Werbot web URL must be `https`, and Telegram accepts only the ports `443`, `80`, `88` and `8443`. Saving sets the webhook at Telegram; polling deletes it.

Every button carries a one-time token bound to its recipient that expires with the approval.

## When a chat fails

A chat that is down or refuses Werbot never blocks a decision. Approvers decide on **Requests**, where the link of each chat message leads. Messages that were not delivered are retried by background jobs, and requests and votes stay in PostgreSQL. Werbot is tested against stand-ins that follow the Slack, Bot Framework and Telegram documentation; a check against live workspaces is on the release checklist.
