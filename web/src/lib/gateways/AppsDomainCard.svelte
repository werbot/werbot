<script lang="ts">
	import { untrack } from 'svelte';
	import { timestampDate } from '@bufbuild/protobuf/wkt';
	import { Banner, Button, toast } from '#lib/ui/index.js';
	import FormField from '#lib/FormField.svelte';
	import { gateways } from '#lib/api.js';
	import { failToast, serverText } from '#lib/errors.js';
	import { fmt } from '#lib/format.js';
	import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { certExpiresSoon } from './cert.js';

	let { pool, ondelete }: { pool: Gateway; ondelete: () => void } = $props();

	// the drawer mounts this per pool; the pool list poll must not overwrite what the person types
	let domain = $state(untrack(() => pool.appsDomain));
	let notAfter = $state(untrack(() => pool.appsCertNotAfter));
	let certPem = $state('');
	let keyPem = $state('');

	const expiring = $derived(notAfter ? certExpiresSoon(timestampDate(notAfter), new Date()) : false);

	async function save(e: SubmitEvent) {
		e.preventDefault();
		try {
			// a missing step-up is handled by the transport and the request repeated
			const { gateway } = await gateways.setAppsDomain({ gatewayId: pool.id, domain: domain.trim(), certPem, keyPem });
			domain = gateway?.appsDomain ?? '';
			notAfter = gateway?.appsCertNotAfter;
			certPem = keyPem = '';
			toast({ tone: 'success', text: m.common_saved() });
		} catch (err) {
			failToast(serverText(err));
		}
	}
</script>

<section aria-labelledby="apps-domain-title">
	<h3 id="apps-domain-title">{m.gateways_apps_title()}</h3>
	{#if notAfter}
		<p class="until">{m.gateways_apps_not_after({ date: fmt(notAfter) })}</p>
		{#if expiring}<Banner tone="alert">{m.gateways_apps_cert_expiring()}</Banner>{/if}
	{/if}
	<form onsubmit={save}>
		<FormField label={m.gateways_apps_domain()} bind:value={domain} placeholder="apps.example.com" maxlength={253} required />
		<FormField label={m.gateways_apps_cert()} bind:value={certPem} multiline rows={4} spellcheck="false" autocomplete="off" placeholder="-----BEGIN CERTIFICATE-----" required />
		<FormField label={m.gateways_apps_key()} bind:value={keyPem} multiline rows={4} spellcheck="false" autocomplete="off" placeholder="-----BEGIN PRIVATE KEY-----" required />
		<div class="wb-actions">
			<Button size={40} type="submit" variant="solid">{m.gateways_apps_save()}</Button>
			<Button size={40} type="button" scheme="w" variant="plain" disabled={!notAfter} onclick={ondelete}>{m.gateways_apps_delete()}</Button>
		</div>
	</form>
</section>

<style>
	section,
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	h3 {
		margin: 0;
		font: var(--miso-font-ui-14-semi);
	}

	.until {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
</style>
