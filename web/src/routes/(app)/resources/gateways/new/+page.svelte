<script lang="ts">
	import { tick } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { durationFromMs, timestampDate } from '@bufbuild/protobuf/wkt';
	import { Button, Checkbox, FilledField, InfoBlock, SettingsCard, Spinner } from '#lib/ui/index.js';
	import { gateways, hosts } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { Gateway, GatewayInstance } from '#lib/gen/werbot/v1/gateway_pb.js';
	import { serverInfo } from '#lib/version.js';
	import InstallTabs from '#lib/gateways/InstallTabs.svelte';
	import OnboardingStatus from '#lib/gateways/OnboardingStatus.svelte';
	import { hostTokenName, serverURL } from '#lib/gateways/onboarding.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { getLocale } from '#lib/paraglide/runtime.js';

	const TOKEN_MS = 3_600_000;
	// an enrollment that began before the token ran out may still show up
	const GRACE_MS = 120_000;
	const info = serverInfo();
	const edition = $derived(page.data.features.edition);

	let name = $state('');
	let withHost = $state(false);
	let busy = $state(false);
	let pool = $state<Gateway>();
	// the join tokens live only in this state: never in the URL, the storage or a log
	let tokens = $state<{ join: string; host?: string; expires: Date }>();
	let expired = $state(false);
	let closed = $state(false);
	let instance = $state<GatewayInstance>();
	let installCard = $state<HTMLElement>();
	let picked = $state<string>();
	// the Linux packages hold the Community gateway; the host option belongs to the Linux command
	const tab = $derived(picked ?? (edition === 'enterprise' && !withHost ? 'docker' : 'linux'));
	// the commands of Docker and Helm need both; Linux does not
	const ready = $derived(!info.failed && !!info.version && !!edition);

	// a failure leaves the pool without a token: the page then offers a new one
	async function issueTokens() {
		if (!pool) return;
		busy = true;
		try {
			const expiresIn = durationFromMs(TOKEN_MS);
			const join = await gateways.createJoinToken({ gatewayId: pool.id, expiresIn, maxUses: 1 });
			const host = withHost ? await hosts.createJoinToken({ name: hostTokenName(pool.name), expiresIn, maxUses: 1 }) : undefined;
			tokens = { join: join.token, host: host?.token, expires: join.expiresAt ? timestampDate(join.expiresAt) : new Date(Date.now() + TOKEN_MS) };
			expired = false;
			closed = false;
		} catch (e) {
			failToast(e);
		} finally {
			busy = false;
		}
	}

	async function create(e: SubmitEvent) {
		e.preventDefault();
		if (pool || busy) return;
		busy = true;
		try {
			pool = (await gateways.createGateway({ name })).gateway;
		} catch (err) {
			failToast(err);
			busy = false;
			return;
		}
		await tick();
		installCard?.focus();
		await issueTokens();
	}

	// the token lives an hour from its answer, whatever the clock of this browser says; its time is shown as the server gave it
	$effect(() => {
		if (!tokens) return;
		const timers = [setTimeout(() => (expired = true), TOKEN_MS), setTimeout(() => (closed = true), TOKEN_MS + GRACE_MS)];
		return () => timers.forEach(clearTimeout);
	});
</script>

<PageHeader title={m.gateways_new_title()} breadcrumbs={[{ label: m.gateways_title(), href: '/resources/gateways' }, { label: m.gateways_new_title() }]}>
	{#snippet toolbar()}
		{#if pool}
			<Button size={40} variant="solid" onclick={() => goto('/resources/gateways')}>{m.gateways_new_done()}</Button>
		{:else}
			<Button size={40} scheme="g" variant="plain" onclick={() => goto('/resources/gateways')}>{m.common_cancel()}</Button>
			<Button size={40} variant="solid" type="submit" form="gateway-new" disabled={busy || !name.trim()}>{m.gateways_new_create()}</Button>
		{/if}
	{/snippet}
</PageHeader>
<PageBody width={760}>
	<form id="gateway-new" onsubmit={create}>
		<SettingsCard icon="hub" title={m.gateways_new_pool()}>
			<div class="stack">
				<p class="hint">{m.gateways_new_intro()}</p>
				<FilledField label={m.gateways_name_label()} bind:value={name} required maxlength={63} disabled={!!pool} />
				<div>
					<Checkbox bind:checked={withHost} disabled={!!pool}>{m.gateways_new_host()}</Checkbox>
					<p class="hint">{m.gateways_new_host_hint()}</p>
				</div>
			</div>
		</SettingsCard>
	</form>
	{#if pool}
		<div class="install" tabindex="-1" role="region" aria-label={m.gateways_new_install()} bind:this={installCard}>
			<SettingsCard icon="laptop" title={m.gateways_new_install()}>
				<div class="stack">
					{#if tokens && !expired}
						<InstallTabs
							webURL={serverURL(pool.relayUrl, location.origin)}
							token={tokens.join}
							hostToken={tokens.host}
							version={info.version}
							{edition}
							{ready}
							bind:tab={() => tab, (v) => (picked = v)}
						/>
						<p class="hint">{m.gateways_new_token_hint({ time: tokens.expires.toLocaleTimeString(getLocale(), { timeStyle: 'short' }) })}</p>
					{:else if busy}
						<Spinner size={20} />
					{:else if !instance}
						<InfoBlock tone="notice" icon="exclam_triangle-line" title={tokens ? m.gateways_new_token_expired() : m.gateways_new_token_none()}>
							{#snippet actions()}
								<Button size={40} variant="solid" onclick={issueTokens}>{m.gateways_new_token_new()}</Button>
							{/snippet}
						</InfoBlock>
					{/if}
					<OnboardingStatus {pool} waitHost={withHost && tab === 'linux'} listening={!!tokens && !closed} bind:instance />
				</div>
			</SettingsCard>
		</div>
	{/if}
</PageBody>

<style>
	.stack {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-16);
	}

	.install:focus {
		outline: none;
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
</style>
