<script lang="ts">
	import { onMount } from 'svelte';
	import { Button, Modal, SettingsCard, Skeleton, toast } from '#lib/ui/index.js';
	import { apps } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import { fmtDay } from '#lib/format.js';
	import type { GetSAMLIdPResponse } from '#lib/gen/werbot/v1/app_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import CopyValue from './CopyValue.svelte';
	import { fingerprint, rotate } from './samlIdp.js';

	/** owners rotate the signing key, owners and admins read the card */
	let { owner }: { owner: boolean } = $props();

	let info = $state.raw<Omit<GetSAMLIdPResponse, '$typeName' | '$unknown'>>();
	let failed = $state(false);
	let busy = $state(false);
	// the rotation step the open dialog confirms
	let asking = $state<'start' | 'promote' | null>(null);

	async function load() {
		failed = false;
		try {
			info = await apps.getSAMLIdP({});
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	// a missing step-up is handled by the transport and the request repeated; a failed step keeps its dialog
	async function step() {
		busy = true;
		try {
			const done = await rotate(apps, asking === 'promote' ? info!.nextCertPem : '');
			info = done.info;
			asking = null;
			if (done.refused) failToast(done.refused);
			else toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(e);
		}
		busy = false;
	}

	onMount(load);
</script>

{#snippet certificate(label: string, copy: string, pem: string)}
	<div class="value">
		<CopyValue {label} {copy} value={pem} />
		{#await fingerprint(pem) then sum}
			<span class="hint">{m.idp_saml_fingerprint({ value: sum })}</span>
		{:catch}
			<span class="hint">{m.idp_saml_fingerprint_unavailable()}</span>
		{/await}
	</div>
{/snippet}

<SettingsCard icon="locker" title={m.idp_saml_title()}>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !info}
		<Skeleton variant="text" lines={3} />
	{:else}
		<div class="body">
			<p class="hint">{m.idp_saml_hint()}</p>
			<CopyValue label={m.idp_saml_entity_id()} copy={m.idp_saml_copy_entity_id()} value={info.entityId} />
			<CopyValue label={m.idp_saml_sso_url()} copy={m.idp_saml_copy_sso_url()} value={info.ssoUrl} />
			<div class="value">
				<CopyValue label={m.idp_saml_metadata()} copy={m.idp_saml_copy_metadata()} value={info.metadataUrl} />
				<a class="hint" href={info.metadataUrl} target="_blank" rel="noreferrer">{m.idp_saml_metadata_open()}</a>
			</div>
			<div class="value">
				{@render certificate(m.idp_saml_cert(), m.idp_saml_copy_cert(), info.certPem)}
				{#if info.certNotAfter}
					<span class="hint">{m.idp_saml_cert_expires({ date: fmtDay(info.certNotAfter) })}</span>
				{/if}
			</div>
			{#if info.nextCertPem}
				{@render certificate(m.idp_saml_next_cert(), m.idp_saml_copy_next_cert(), info.nextCertPem)}
			{/if}
			{#if owner}
				<div class="wb-actions">
					<Button size={40} scheme="g" variant="plain" disabled={busy} onclick={() => (asking = 'start')}>{m.idp_saml_rotate_start()}</Button>
					<Button size={40} variant="solid" disabled={busy || !info.nextCertPem} onclick={() => (asking = 'promote')}>{m.idp_saml_rotate_promote()}</Button>
				</div>
			{/if}
		</div>
	{/if}
</SettingsCard>

<Modal open={asking !== null} onclose={() => (asking = null)} title={asking === 'promote' ? m.idp_saml_rotate_promote() : m.idp_saml_rotate_start()}>
	{asking === 'promote' ? m.idp_saml_rotate_promote_confirm() : m.idp_saml_rotate_start_confirm()}
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (asking = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" disabled={busy} onclick={step}>
			{asking === 'promote' ? m.idp_saml_rotate_promote() : m.idp_saml_rotate_start()}
		</Button>
	{/snippet}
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

	.hint {
		margin: 0;
		overflow-wrap: anywhere;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
</style>
