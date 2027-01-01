---
title: Approval chains
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise lets a manual [approval policy](/jit/#approval-policies) ask for several approvals in order: an approval chain of steps, each approved by N of its M people before the next one starts. It needs a [license](/enterprise/license/) with the feature `approval_chains`. Without a chain, the first vote of an approver decides a request ([votes and approval rules](/jit/#votes-and-approval-rules)).

## Setting up a chain

Open **Policies, Approval chains** (owners and admins). The page lists the manual approval policies; **Chain** marks those with a chain. Pick a policy to edit its chain:

- **Steps**: 1 to 10, approved in the order shown. The arrows move a step, the bin removes it.
- **Add user** and **Add team**: the people of the step, at most 100 users and 20 teams. A user must be an enabled member of the organization, and nobody may be named twice in one step.
- **Approvals needed**: how many different people of the step must approve it, 1 to 10. A step needs at least that many people.
- **Step timeout**: empty for no deadline of its own, otherwise 1 minute to 24 hours (`30m`, `1h30m`).

**Save chain** asks for your second factor again if you have one. Saving makes `chain` the approval rule of the policy; **Delete chain** gives the policy back the core rule. Both are audited (`approval_chain.set` with the number of steps, `approval_chain.delete`). The same works over the API: `werbot.ee.v1.ApprovalChainService` (`GetChain`, `SetChain`, `DeleteChain`).

An `auto` policy never has a chain: `approval rules apply only to manual policies`.

## How a request goes through a chain

A chain decides every request that its policy governs: access requests, [command approvals](/policies/#command-approvals) and agent plans. Break-glass requests stay outside chains: they are approved at once, as without a chain ([Break-glass](/jit/#break-glass)).

- **Snapshot.** When the request is created, Werbot keeps a snapshot of the chain, with the teams resolved to their members at that moment. A snapshot is at most 64 KiB (about 1500 approvers in all steps); a larger one refuses the request with `approval rule failed`. Later edits of the chain, the policy or a team change only new requests.
- **Steps.** The people of the current step get the request email. A step is approved when the number of its people who approved reaches **Approvals needed**; then the next step starts and its people get the email. The approval of the last step approves the request. The request on **Requests** shows its current step, the step deadline and every vote.
- **One vote per person.** A person votes once per request, and the vote counts only for the step it was cast on.
- **A deny ends it.** One deny by a person of the current step denies the request at once. An owner or admin may deny any request but their own, also outside the chain. An owner or admin who already voted on a request cannot vote on it again, a deny included (`you have already voted on this request`); another owner or admin can still deny it.
- **The requester never votes.** The requester (for an agent: its sponsor) is never counted in a step, whatever `four_eyes` says.
- **Timeouts never approve.** A step past its timeout ends the request as `expired`, never as approved.

### Refused at creation

When a step has fewer people than its **Approvals needed**, the requester not counted, the request is refused with `no one can approve this request` and nothing is stored. Werbot checks this when the request is created, before modules add approvers: the [on-call](/enterprise/oncall/) mode **Add the people on call as approvers** cannot rescue such a step. Give every step enough people besides those who may ask.

### The same people in several steps

A person who approved one step cannot vote on a later step of the same request. When a later step has too few people left who have not voted, it can never be approved: the request waits until the step timeout or the request deadline and then expires. It never turns into an approval. Name different people in each step, or enough people that a step can be approved without those who voted before.

### Step timeouts and the request deadline

Every request also has its own deadline: `request_pending_ttl` for access requests and plans (default 1 hour), `command_approval_ttl` for command approvals (default 5 minutes), set on **Settings, General** ([Organization settings](/jit/#organization-settings)). The deadline counts from the creation of the request and ends it as `expired` whatever step it is on. If the step timeouts add up to more than that, the last steps may never start: raise the setting or shorten the timeouts.

## Several policies

When several manual policies match one request, a chain applies when one of them has it; when several have a chain, the chain of the first of them in name order applies. Under a chain, only the people of its steps approve: the approvers of the policies do not. A policy whose rule belongs to another module conflicts with a chain: such a request is refused with `conflicting approval rules`.

## License

- **Expired license.** After the grace period, requests keep following their chains ([Frozen settings](/enterprise/license/#frozen-settings)). With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. A chain can still be deleted (**Delete chain**, audited as `approval_chain.delete`); saving a chain is refused with `license expired`. The page shows a warning.
- **No license or a license without `approval_chains`.** New requests under a policy with a chain are refused with `approval rule unavailable`, and approvals of pending ones are refused the same way. An owner or admin can still deny them, and they still expire.
- **Back to the core rule without the feature.** On **Policies, Approval policies**, open the policy and press **Reset to core rule** (`UpdateApprovalPolicy` with `rule: ""`; it needs no Enterprise feature). Requests created before keep their chain. The stored chain stays in the database but no longer applies; a later **Save chain** replaces it.
