<script lang="ts">
	import { onMount } from 'svelte';
	import { Button, Modal, SettingsCard, Skeleton, Toggle, toast } from '#lib/ui/index.js';
	import { apps } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import FormField from '#lib/FormField.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import type { OIDCClient } from '#lib/gen/werbot/v1/app_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { clientError, createClient, putClient, readClient, saveRequest } from './oidcClient.js';

	interface Props {
		resourceId: string;
		/** the card hides outside its tab but stays mounted: the page shows the PKCE warning on every tab */
		visible: boolean;
		/** undefined while loading, null without a client */
		client?: OIDCClient | null;
	}

	let { resourceId, visible, client = $bindable() }: Props = $props();

	let failed = $state(false);
	let busy = $state(false);
	let text = $state('');
	let pkce = $state(true);
	// shown once: the secret lives only while its dialog is open
	let secret = $state('');
	let rotating = $state(false);
	let disabling = $state(false);

	const request = $derived(saveRequest(resourceId, text, pkce));

	function show(next: OIDCClient | null) {
		client = next;
		text = next?.redirectUris.join('\n') ?? '';
		pkce = next?.pkce ?? true;
	}

	async function load() {
		failed = false;
		try {
			show(await readClient(apps, resourceId));
		} catch (e) {
			failed = true;
			failToast(clientError(e));
		}
	}

	// a missing step-up is handled by the transport and the request repeated
	async function run(action: () => Promise<void>) {
		busy = true;
		try {
			await action();
		} catch (e) {
			failToast(clientError(e));
		}
		busy = false;
	}

	const enable = () =>
		run(async () => {
			const made = await createClient(apps, resourceId);
			show(made.client);
			secret = made.secret;
			if (made.existed) toast({ tone: 'warning', text: m.idp_oidc_exists() });
		});

	function save(e: SubmitEvent) {
		e.preventDefault();
		const input = request;
		if (!input) return;
		run(async () => {
			const saved = await putClient(apps, input);
			show(saved.client);
			secret = saved.secret;
			toast({ tone: 'success', text: m.common_saved() });
		});
	}

	const rotate = () =>
		run(async () => {
			secret = (await apps.rotateOIDCSecret({ resourceId })).clientSecret;
			rotating = false;
		});

	const disable = () =>
		run(async () => {
			await apps.deleteOIDCClient({ resourceId });
			show(null);
			disabling = false;
			toast({ tone: 'success', text: m.common_deleted() });
		});

	onMount(load);
</script>

{#snippet value(label: string, copy: string, text: string)}
	<div class="value">
		<span class="cap">{label}</span>
		<CopyKey line value={text} label={copy} failed={m.idp_oidc_copy_failed()} />
	</div>
{/snippet}

{#if visible}
	<SettingsCard icon="locker" title={m.idp_oidc_title()}>
		{#if failed}
			<LoadFailed onretry={load} />
		{:else if client === undefined}
			<Skeleton variant="text" lines={3} />
		{:else if client === null}
			<div class="body">
				<p class="hint">{m.idp_oidc_hint()}</p>
				<div><Button size={40} variant="solid" disabled={busy} onclick={enable}>{m.idp_oidc_enable()}</Button></div>
			</div>
		{:else}
			<form class="body" onsubmit={save}>
				{@render value(m.idp_oidc_client_id(), m.idp_oidc_copy_client_id(), client.clientId)}
				{@render value(m.idp_oidc_issuer(), m.idp_oidc_copy_issuer(), client.issuer)}
				{@render value(m.idp_oidc_discovery(), m.idp_oidc_copy_discovery(), client.discoveryUrl)}
				<FormField
					label={m.idp_oidc_redirect_uris()}
					hint={m.idp_oidc_redirect_uris_hint()}
					bind:value={text}
					multiline
					rows={3}
					spellcheck="false"
					autocomplete="off"
					required
				/>
				<div class="value">
					<Toggle bind:checked={pkce}>{m.idp_oidc_pkce()}</Toggle>
					<p class="hint">{m.idp_oidc_pkce_hint()}</p>
				</div>
				<div class="wb-actions">
					<Button size={40} type="submit" variant="solid" disabled={busy || !request}>{m.settings_save()}</Button>
					<Button size={40} type="button" scheme="g" variant="plain" disabled={busy} onclick={() => (rotating = true)}>{m.idp_oidc_rotate()}</Button>
					<Button size={40} type="button" scheme="w" variant="plain" disabled={busy} onclick={() => (disabling = true)}>{m.idp_oidc_disable()}</Button>
				</div>
			</form>
		{/if}
	</SettingsCard>
{/if}

<Modal bind:open={rotating} title={m.idp_oidc_rotate()}>
	{m.idp_oidc_rotate_confirm()}
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (rotating = false)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" disabled={busy} onclick={rotate}>{m.idp_oidc_rotate()}</Button>
	{/snippet}
</Modal>

<Modal bind:open={disabling} title={m.idp_oidc_disable()}>
	{m.idp_oidc_disable_confirm()}
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (disabling = false)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" disabled={busy} onclick={disable}>{m.idp_oidc_disable()}</Button>
	{/snippet}
</Modal>

<Modal open={secret !== ''} onclose={() => (secret = '')} title={m.idp_oidc_secret_title()} width={560}>
	<div class="body">
		<p class="hint">{m.idp_oidc_secret_once()}</p>
		<CopyKey value={secret} label={m.idp_oidc_copy()} failed={m.audit_export_copy_failed()} />
	</div>
</Modal>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.value {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-04);
	}

	.cap {
		font: var(--miso-font-ui-11-semi);
		letter-spacing: 0.04em;
		text-transform: uppercase;
		color: var(--miso-txt-tertiary);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
</style>
