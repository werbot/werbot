<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { Banner, Skeleton } from '#lib/ui/index.js';
	import ClientCard from '#lib/cli/ClientCard.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { oauthConsent } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { GetAuthRequestResponse } from '#lib/gen/werbot/v1/oauth_pb.js';
	import OrgHintGate from '#lib/orgs/OrgHintGate.svelte';
	import { enterConsent, loadConsentTarget, type ConsentTarget } from '#lib/orgs/switch.js';
	import { m } from '#lib/paraglide/messages.js';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();

	const id = page.url.searchParams.get('id') ?? '';
	let client = $state<GetAuthRequestResponse>();
	let expired = $state(!id);
	// the organization does not list the MCP client's domain
	let blocked = $state(false);
	let failed = $state(false);
	let busy = $state(false);
	// werbot login --org: approved only in the organization it names
	let target = $state<ConsentTarget>({ kind: 'here' });

	// NotFound: the request expired, was answered, or the id is not a request
	function fail(e: unknown) {
		const err = ConnectError.from(e);
		if (err.code === Code.NotFound || err.code === Code.InvalidArgument) expired = true;
		else if (err.code === Code.PermissionDenied && err.rawMessage.includes('client domain is not allowed')) blocked = true;
		else failToast(e);
	}

	async function load() {
		failed = false;
		try {
			const found = await oauthConsent.getAuthRequest({ id });
			target = await loadConsentTarget(found.orgHint, data.session.organization);
			client = found;
		} catch (e) {
			fail(e);
			failed = !expired && !blocked;
		}
	}

	// switches to the organization the request names first (enterConsent); the
	// identity provider of that organization brings the browser back here
	async function enter(): Promise<boolean> {
		const entered = await enterConsent(target, page.url.pathname + page.url.search, () => oauthConsent.getAuthRequest({ id }));
		if (entered.request) {
			client = entered.request;
			target = { kind: 'here' };
		}
		return entered.approve;
	}

	// both answers hand the browser to op's callback, which redirects to the CLI
	async function decide(approve: boolean) {
		busy = true;
		try {
			if (approve && !(await enter())) return void (busy = false);
			const { redirectUrl } = approve ? await oauthConsent.approveAuthRequest({ id }) : await oauthConsent.denyAuthRequest({ id });
			location.assign(redirectUrl);
		} catch (e) {
			fail(e);
			busy = false;
		}
	}

	onMount(() => {
		if (id) load();
	});
</script>

<!-- only an MCP client names an agent or meets the domain list -->
<PageHeader title={client?.agentName || blocked ? m.cli_authorize_agent_title() : m.cli_authorize_title()} />
<PageBody width={680}>
	{#if expired}
		<Banner tone="info">{m.cli_authorize_expired()}</Banner>
	{:else if blocked}
		<Banner tone="info">{m.cli_authorize_domain_blocked()}</Banner>
	{:else if failed}
		<LoadFailed onretry={load} />
	{:else if !client}
		<Skeleton variant="text" lines={4} />
	{:else}
		<OrgHintGate {target}>
			<ClientCard
				{client}
				hint={m.cli_authorize_hint}
				approve={m.cli_authorize_approve()}
				deny={m.cli_authorize_deny()}
				{busy}
				onapprove={() => decide(true)}
				ondeny={() => decide(false)}
			/>
		</OrgHintGate>
	{/if}
</PageBody>
