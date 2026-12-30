---
title: MSP
sidebar:
  badge:
    text: Enterprise
---

A managed service provider (MSP) can create an organization for each of its customers under its own one, limit it, enter it for a short time to look into a problem, and get a signed report of who was active. The customer owns the organization and decides who gets in. It needs a [license](/enterprise/license/) with the feature `msp`; in the cloud the MSP needs the plan Enterprise.

This page is for the MSP. The rules for both sides, with what the customer decides and sees, are in [Organizations of an MSP](/msp/).

Owners and admins of the MSP open **Organization, MSP**. It lists the organizations that the MSP created, with their state, their setting **MSP access**, the people and agents active since the first day of this month (UTC), and their quotas. An organization that an MSP created cannot create others.

Creating, inviting, setting or removing a quota, entering and generating the signing key of the report need a [fresh second factor](/mfa/#fresh-mfa-for-admin-actions).

## Create an organization

**Create child organization** asks for the name and the email address of the first owner, who gets an invitation that is valid for 7 days. Use the address of the customer: whoever accepts it controls the organization. You do not become a member.

On your own installation, [verify the email domain](/sso/#verified-domains) of your organization before you create the first one. As soon as there is a second organization, the login page offers your identity providers only for addresses of a verified domain, and an instance admin who signs in through one without it cannot manage the installation. When that would leave nobody who manages it, the organization is not created. [More about this](/msp/#create-a-child).

If the invitation expired or went to a wrong address, use **Invite again** in the list. The earlier link stops working. This is possible until the first person has joined.

You can create 20 organizations an hour. An organization cannot be moved to another MSP. When the customer leaves you, whoever runs the server [detaches it](/msp/#detach-a-child). It is then gone from your usage report, also for past days, so download the report first.

In the cloud a new organization is on [Free](/cloud/plans/), and its owner subscribes to another plan. Your subscription does not cover it. If you began with a trial, you can have at most 3 organizations of customers until the [first payment](/cloud/billing/#customers-of-an-msp) for your own subscription.

## Set a quota

A quota lowers a limit of the customer: `active_humans`, `active_agents`, `gateway_pools` or `relay_connections`. It cannot raise what the plan of the customer allows. It ends nothing that exists and refuses only what is new.

**Remove quota** takes it away. That works also after your license has expired or your plan has lost `msp`. If the license was deleted or a new one has no `msp`, only the operator of the server can remove a quota, [with SQL](/msp/#remove-a-quota).

## Enter

**Enter** asks for a reason of 10 to 1000 characters and a time of 15 minutes to 4 hours. The customer chooses under **MSP access** what happens next:

- **Approval**, the default: the owners of the customer get your request and decide. It waits up to 12 hours.
- **Standing**: the access starts at once, and the owners get an email. An installation that cannot send email refuses such an entry.

When the access runs, **Open organization** on **MSP** takes you there. **End access** in the banner there ends it early. On **MSP** you can also end it, or take back a request with **Withdraw**. The members see a banner while you are in, the owners can end your access at any time, and what you do is in the audit log of the customer. After an owner has revoked or denied an entry, the next ones need an approval for 24 hours, for everybody of the MSP.

### What you can do there

You **can** see resources, members, policies, settings, gateways, sessions and the audit log, check what a policy decides, test connections that are set up, and watch recordings and live sessions. You can connect to a resource only when a person of the customer gives you access to it, each time anew.

You **cannot** change anything: no resource, gateway, person, role, policy or setting. You do not see passwords and keys that Werbot stores, or the text of commands and queries outside a recording. You approve nothing and export nothing, and the CLI, web applications, cloud consoles and clusters of the customer are closed to you.

So entering is for finding out what is wrong and telling the customer what to do. For daily work the customer [invites your technician](/msp/#daily-work) as an ordinary member or admin. That takes a place in the plan of the customer. When the technician leaves you, the membership must be ended at each customer.

### If you cannot enter

| Reason | What to do |
| --- | --- |
| You have no second factor in Werbot | Add an authenticator app or a passkey. The second factor of your identity provider does not count. |
| Your session is bound to the identity provider of the MSP | [Verify the domain](/sso/#verified-domains) of your email in the organization of the MSP and sign in again, or sign in with a password and a second factor if the organization allows it. An account that the identity provider created has no password: verify the domain. |
| Your membership in some organization is disabled | Ask that organization to remove or enable you. One customer who disables you closes the entry to all others. |
| You are a member of the customer, also a disabled one | Work there with your membership. |
| The customer is being deleted | Nobody can enter. |
| Nobody there is an enabled owner | **Standing** starts no access then, and nobody can approve a request. |
| You sent 5 entries to this customer in the same clock hour, refused ones included | Wait for the next hour. |
| `email delivery is not configured` | **Standing** needs email: the operator of the server sets it up, or the customer changes to **Approval**. |

In a parent organization that enforces SSO and has not verified the domain of its people, only an owner who signs in with a password can enter a child organization.

## Usage report

The report is a CSV file with one line for each organization that you created:

```csv
org_id,org_name,humans,agents,from,to
0b6f3f0e-6a0e-4a51-9a35-0c6f4e0f7a11,Acme,3,1,2026-10-01,2026-11-01
```

`humans` and `agents` are those who were [active](/usage/#who-is-active) on at least one day of the period. A person of the MSP who entered is not counted. A technician whom the customer invited is.

The period is made of whole UTC days. `from` is in it and `to` is not, so October is `2026-10-01` to `2026-11-01`. Over the API both are midnights UTC, and another time is refused. The numbers are kept for 400 days, so `from` can be at most 400 days ago. `to` can be today at the latest: the present day is not over and is not in the report.

Organizations whose data is being deleted or is gone, and those that were [detached](/msp/#detach-a-child), are not in the report, whatever the period, and the report does not say that they are missing. Download the report of a period before that. The data of a deleted organization stays for [at least 30 days](/organization-data/#delete-the-organization).

A name that a spreadsheet would read as a formula begins with `'` in the file.

### Check the signature

An owner of the MSP first makes a key with **Generate signing key** under **Usage report**. It is shown once, so store it at once. A new key replaces the earlier one, and with it later reports are signed. Without a key the report answers `report key not configured`.

Each report comes with a signature, `sha256=` and the HMAC-SHA256 of the file in hex. The page shows it after the download. It is not in the file, so copy it before you leave the page. The API returns it in the field `signature` and in the header `X-Werbot-Signature`. To check a file that you have not changed:

```sh
openssl dgst -sha256 -mac HMAC -macopt hexkey:<key> report.csv
```

The output ends with the same hex digits as the signature. Opening the file in a spreadsheet and saving it changes the bytes, and the signature no longer fits. Whoever has the key can also sign, so give it only to those who check reports.

## When the license or the plan ends

- **Expired license or frozen plan.** You see the list and the report and can remove quotas. Nothing can be created, limited or entered, and no signing key can be generated.
- **A plan without `msp`.** You see the list and can remove quotas. The rest answers `feature not licensed`.
- **Deleted license, or a new one without `msp`.** The page is closed.

The organizations of your customers keep working in each case, and quotas that are set still apply. An access that runs goes on until its end.

## Delete

Your customers delete their organizations themselves. You can delete yours only when none is left under it: `organization has child organizations`. One that was deleted counts until its data is removed, at least 30 days later. In the cloud [cancel your subscription first](/cloud/billing/#leave-as-an-msp).
