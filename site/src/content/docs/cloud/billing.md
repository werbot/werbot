---
title: Billing
---

Werbot Cloud is not open yet. This page describes what you will pay there, when, what happens when a payment fails and how to leave.

## Plans

There are three [plans](/cloud/plans/): Free, Team and Enterprise. Free needs no card. A person who owns 3 organizations on Free cannot create another one, or restore a deleted one on Free. Organizations that an [MSP](/msp/) created do not count.

## Who can pay

Owners and admins see **Organization, Billing**. Only an owner can start a subscription, change the plan or open the Billing Portal. Each of these asks for your second factor if you have one or the organization requires one.

## Subscribe

An owner starts Team or Enterprise under **Organization, Billing**, which opens Stripe Checkout. A card is required. The first subscription of an organization begins with a 14-day trial, and a later one has no trial. Use during the trial is not billed, but whoever is active on the day on which the trial ends counts in the first paid period.

## The invoice

The subscription is monthly. Stripe charges the base price of the plan at the start of each period. It charges for people and agents after the period, for everyone who was active in it, also those you removed later. Days are UTC days, and the day on which a period ends counts in the next period.

[Usage and limits](/usage/) says who counts as active. **Organization, Billing** shows the numbers of the running period, and **Organization, Usage** lists who was active in the last 30, 90 or 365 days.

Stripe computes the tax from your billing address and your tax ID.

## The Billing Portal

The Billing Portal of Stripe is where an owner changes the card, reads invoices, enters a tax ID and cancels the subscription at the end of the period. It also works while the organization is suspended or blocked. Starting a subscription and changing the plan do not. Neither stops the subscription: cancel it in the Portal if you do not want to go on paying.

## Change between Team and Enterprise

While the subscription is active, an owner can move it to the other plan. Werbot first shows a preview of the next invoice, which is not the final sum. The base price is prorated. People and agents are billed at the new price for the whole period.

A move from Enterprise to Team stops [the Enterprise functions](/failure-modes/#a-function-leaves-a-plan-and-comes-back) at once, sign-in through SAML or LDAP included. Werbot sends no letter about this move, and refuses it when no owner could sign in without SAML or LDAP: set a password for an owner first.

## When a payment fails

While Stripe retries the payment, the plan is past due. Owners and admins see a banner, and everything works. An owner can change the card in the Billing Portal.

When the retries end without a payment, the plan is frozen. [Settings are frozen](/failure-modes/#a-frozen-plan), while sign-in and access controls keep working. Werbot writes to the owners. To end the freeze, pay the open invoice under **Organization, Billing**. If a new billing period began meanwhile, its invoice is then charged to your card too.

After 14 days of freeze the plan becomes Free. Werbot cancels the subscription, and the cancel makes no invoice for the use of the running period. Invoices that are already open stay at Stripe.

You can pay and [export your data](/cloud/data-lifecycle/#export) while the plan is past due or frozen.

## Cancel

A subscription that you cancel in the Billing Portal runs to the end of its period, and then the plan is Free. The owners get a letter about the cancel. A last invoice follows the end of the period, for the people and agents of that period.

## What Free deletes

On Free, audit data older than 30 days and recordings older than 7 days are deleted for good. Export what you want to keep before the plan changes: [data lifecycle](/cloud/data-lifecycle/#retention-by-plan).

## Letters and passwords

If no owner could sign in on Free without SAML or LDAP, the letter about a failed payment or a cancel has a link that sets a password. When the plan becomes Free and that is still so, the owners get a new link. A link goes to owners with a confirmed address and works once, for 72 hours. The operator of Werbot Cloud can send another one only while no owner can sign in, so not while SAML or LDAP still works for you.

## Delete the organization

When you [delete the organization](/cloud/data-lifecycle/#delete-the-organization), Werbot sets the subscription to end with its period. The people and agents of that period are still invoiced after it. If you restore the organization before the period ends, the subscription renews again. A cancel that you made yourself stays. If the period has ended, the plan is Free after the restore, and the next daily run deletes data older than Free keeps. [Export](/cloud/data-lifecycle/#export) before you restore, and then start a new subscription.

When the organization is removed for good, Werbot cancels what is left of the subscription. Stripe invoices the use that is not billed yet and credits nothing for the rest of the period. Your customer record and invoices stay at Stripe.

## Customers of an MSP

Each organization that an [MSP](/msp/) created has a plan of its own. It starts on Free, and its owner subscribes for it. The subscription of the MSP does not pay for it. The MSP itself needs the plan Enterprise.

An MSP that has had a trial can have at most 3 such organizations until its first payment, also on a later subscription without a trial. Organizations that are suspended or wait for their deletion count too. The first payment is the first paid invoice above zero, which comes after a trial. It can take up to a day until Werbot sees it and the limit ends.

## Leave as an MSP

The organization of the MSP can be deleted only after all organizations of its customers are removed for good, which takes at least 30 days. Its subscription is charged until then. To avoid that:

1. Download the last [usage report](/enterprise/msp/#usage-report): it is closed on Free. [Free also deletes](#what-free-deletes) older audit data and recordings of the MSP.
2. An owner cancels the subscription of the MSP in the [Billing Portal](#the-billing-portal). At the end of the period its plan becomes Free. It can then create and enter no organization, but it can still [remove a quota](/msp/#remove-a-quota).
3. The owner of each customer organization deletes it, if the customer wants that.
4. When the last one is removed, an owner deletes the organization of the MSP.

If a customer stays, the organization of the MSP stays too, on Free.

## When Stripe cannot be reached

Access is not affected, and no plan changes because of it. Werbot tries again later. Until Stripe answers, you cannot pay through Werbot or change the plan.
