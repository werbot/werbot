---
title: Werbot Cloud
sidebar:
  label: Overview
  order: 0
---

Werbot Cloud is not open yet. Nobody can sign up there, and what these pages say can still change.

In Werbot Cloud we run the server, its database and the storage of the recordings. You run the [gateways](/gateway-install/) in your own network, next to your servers and databases. If you would rather run everything yourself, [install Werbot](/install/).

## Pages about the cloud

| Page | What it answers |
| --- | --- |
| [Sign up](/cloud/signup/) | How to create an account and an organization |
| [Plans](/cloud/plans/) | What Free, Team and Enterprise allow, and what happens above a limit |
| [Billing](/cloud/billing/) | What you pay and when, and how to change the plan or cancel |
| [Data lifecycle](/cloud/data-lifecycle/) | How long data is kept, who can reach it, how to export and delete it |
| [API limits](/cloud/api-limits/) | How many requests an organization can send, and how long a query may take |
| [MSP](/enterprise/msp/) | How a service provider manages the organizations of its customers |

## Pages that also hold for the cloud

- [Single sign-on](/sso/) with your identity provider, and [second factors](/mfa/)
- [Install a gateway](/gateway-install/) and [Gateways](/gateway/). We make the settings of the server that they name.
- [Organizations](/organizations/): members, invitations, several organizations
- [Support access](/support-access/): how our support gets into your organization, and what it can see there
- [Data of an organization](/organization-data/): keys, your own recording bucket, the export and the deletion
- [Usage and limits](/usage/): who counts as active

## Updates of the servers

An update stops all servers of the cloud together, for a few minutes. Meanwhile nobody can sign in or open a session. Web terminals and relayed SSH connections end. In a [web application](/apps/#failures) and in the API of a [Kubernetes cluster](/kubernetes/) requests get `503` after about 30 seconds, until the servers are back. Other sessions through your gateways go on, but what needs an approval is refused. If your organization uses the [lock mode](/jit/#lock-mode) `strict`, all of them end about a minute after the gateway loses the server.
