<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { Banner, Button, SettingsCard } from '#lib/ui/index.js';
	import ClientCard from '#lib/cli/ClientCard.svelte';
	import FormField from '#lib/FormField.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { oauthConsent } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { LookupDeviceCodeResponse } from '#lib/gen/werbot/v1/oauth_pb.js';
	import OrgHintGate from '#lib/orgs/OrgHintGate.svelte';
	import { enterConsent, loadConsentTarget, type ConsentTarget } from '#lib/orgs/switch.js';
	import { m } from '#lib/paraglide/messages.js';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();

	let userCode = $state(page.url.searchParams.get('user_code') ?? '');
	let client = $state<LookupDeviceCodeResponse>();
	let outcome = $state<'done' | 'denied'>();
	let busy = $state(false);
	// werbot login --device --org: approved only in the organization it names
	let target = $state<ConsentTarget>({ kind: 'here' });

	// a mistyped, expired or answered code is NotFound; a malformed one InvalidArgument
	function fail(e: unknown) {
		const code = ConnectError.from(e).code;
		failToast(code === Code.NotFound || code === Code.InvalidArgument ? m.device_not_found() : e);
	}

	async function lookup(e?: SubmitEvent) {
		e?.preventDefault();
		busy = true;
		try {
			const found = await oauthConsent.lookupDeviceCode({ userCode });
			target = await loadConsentTarget(found.orgHint, data.session.organization);
			client = found;
		} catch (err) {
			fail(err);
		}
		busy = false;
	}

	// switches to the organization the code names first (enterConsent); the
	// identity provider of that organization brings the browser back with the code
	async function enter(): Promise<boolean> {
		const entered = await enterConsent(target, '/device?user_code=' + encodeURIComponent(userCode), () => oauthConsent.lookupDeviceCode({ userCode }));
		if (entered.request) {
			client = entered.request;
			target = { kind: 'here' };
		}
		return entered.approve;
	}

	async function decide(approve: boolean) {
		busy = true;
		try {
			if (approve && !(await enter())) return void (busy = false);
			await (approve ? oauthConsent.approveDeviceCode({ userCode }) : oauthConsent.denyDeviceCode({ userCode }));
			outcome = approve ? 'done' : 'denied';
		} catch (e) {
			fail(e);
			client = undefined;
		}
		busy = false;
	}

	// the CLI's verification link carries the code: look it up at once, the person still approves
	onMount(() => {
		if (userCode) lookup();
	});
</script>

<PageHeader title={m.device_title()} />
<PageBody width={680}>
	{#if outcome === 'done'}
		<Banner tone="success">{m.device_done()}</Banner>
	{:else if outcome === 'denied'}
		<Banner tone="info">{m.device_denied()}</Banner>
	{:else if client}
		<OrgHintGate {target}>
			<ClientCard
				{client}
				hint={m.device_hint}
				approve={m.device_approve()}
				deny={m.device_deny()}
				{busy}
				onapprove={() => decide(true)}
				ondeny={() => decide(false)}
			/>
		</OrgHintGate>
	{:else}
		<SettingsCard>
			<form onsubmit={lookup}>
				<FormField label={m.device_code_label()} bind:value={userCode} required maxlength={16} autocomplete="off" />
				<div><Button size={40} type="submit" variant="solid" disabled={busy}>{m.device_lookup()}</Button></div>
			</form>
		</SettingsCard>
	{/if}
</PageBody>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}
</style>
