---
title: Sign up
---

Werbot Cloud is not open yet. This page describes how the sign-up works once it is.

You need an email address at which you can receive a letter. The sign-up creates your account and an organization that you own, on the plan [Free](/cloud/plans/).

## Ask for the link

1. Open `/signup`, enter your work email and pass the check that you are a person.
2. Send the form. The page says that a link is on its way if the address can receive email.
3. Open the link in the letter. It works once and for 1 hour. Opening the page does not use it up, only creating the account does.

The page gives this answer for every address, also when no letter goes out. Otherwise anybody could use it to find out who has an account. An address that is not written correctly is the exception: the form refuses it at once.

## No letter came

Look in the spam folder first and check the address for typing errors. Werbot sends no letter to

- an address of a service for temporary mailboxes;
- a domain that has no mail server;
- anybody for a while, after many requests in a short time.

Use the address of your company or your usual mailbox. If you asked several times, wait before you try again.

## Create the account

The page behind the link asks for:

| Field | Rule |
| --- | --- |
| Your name, organization name | 1 to 128 characters, no web address and no invisible characters |
| Password | 12 to 256 characters |

The organization does not need a unique name. After an error, such as a password that is too short, the link still works. When it has expired, start again on `/signup`. When you have used it, your account exists: sign in.

The page signs you in when the account is ready. If that fails, it shows a link to the sign-in page: use the email address and the password. Then:

1. Set up a [second factor](/mfa/) and make recovery codes. The sign-up gives you none.
2. Install your first [gateway](/gateway-install/).
3. Invite the others under **People, Members**. [Plans](/cloud/plans/) has the limits of Free.
4. Make a second person an owner. Nobody in the organization can reset [lost factors](/mfa/#lost-factors). If you lose all of yours, the other owner can still manage the organization.

## If you have an account already

When you send the form behind the link, the page says that the account exists, and nothing is created. Sign in instead. Somebody who accepted an invitation to an organization has an account too: one account can belong to [several organizations](/organizations/#accounts-shared-by-several-organizations).

## If your company uses Werbot Cloud

You can sign up with an address of a domain that another organization [verified](/sso/#verified-domains). You then have an organization of your own and are not a member of the other one. To join that one, ask its owner or an admin for an invitation.
