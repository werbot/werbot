<script lang="ts">
	import { Button, InfoBlock, SettingsCard, toast } from '#lib/ui/index.js';
	import { secretStores } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import type { GetWorkloadIdentityResponse } from '#lib/gen/werbot/v1/secret_store_pb.js';
	import { m } from '#lib/paraglide/messages.js';

	// the organization's workload identity for store setup: the CA of the gateways'
	// client certificates and, while the server signs workload JWTs, their issuer and JWKS.
	// Loaded on Show only: the first load creates the organization's CA.
	let identity = $state<GetWorkloadIdentityResponse | null>(null);
	let loading = $state(false);

	async function show() {
		loading = true;
		try {
			identity = await secretStores.getWorkloadIdentity({});
		} catch (e) {
			failToast(e);
		}
		loading = false;
	}

	async function copy(text: () => Promise<string>) {
		try {
			await navigator.clipboard.writeText(await text());
			toast({ tone: 'success', text: m.ca_copied() });
		} catch {
			failToast(m.ca_copy_failed());
		}
	}

	// the key set itself, for stores that take an uploaded JWKS instead of its URL; read through
	// this origin (the page may not reach the public URL: CSP connect-src 'self'), the keys are the same
	async function jwks(): Promise<string> {
		const r = await fetch(new URL(identity?.jwksUri ?? '', location.origin).pathname);
		if (!r.ok) throw new Error(r.statusText);
		return r.text();
	}
</script>

<SettingsCard title={m.secretstores_workload_title()}>
	<div class="body">
		<p class="hint">{m.secretstores_workload_hint()}</p>
		{#if !identity}
			<p class="hint">{m.secretstores_workload_show_hint()}</p>
			<div class="actions">
				<Button size={40} variant="plain" disabled={loading} onclick={show}>{m.secretstores_workload_show()}</Button>
			</div>
		{:else}
			{#if identity.issuer}
				<div class="item">
					<span class="caption">{m.secretstores_workload_issuer()}</span>
					<CopyKey line value={identity.issuer} />
				</div>
				<div class="item">
					<span class="caption">{m.secretstores_workload_jwks_uri()}</span>
					<CopyKey line value={identity.jwksUri} />
				</div>
			{:else}
				<InfoBlock tone="warning">{m.secretstores_workload_no_jwt()}</InfoBlock>
			{/if}
			<div class="item">
				<span class="caption">{m.secretstores_workload_ca()}</span>
				<pre class="pem">{identity.caPem}</pre>
			</div>
			<div class="actions">
				<Button size={40} variant="plain" iconLeft="content_copy" onclick={() => copy(async () => identity?.caPem ?? '')}>
					{m.secretstores_workload_copy_ca()}
				</Button>
				{#if identity.issuer}
					<Button size={40} variant="plain" iconLeft="content_copy" onclick={() => copy(jwks)}>{m.secretstores_workload_copy_jwks()}</Button>
				{/if}
			</div>
		{/if}
	</div>
</SettingsCard>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.item {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-04);
		min-width: 0;
	}

	.hint,
	.caption {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.pem {
		margin: 0;
		padding: var(--miso-sp-08) var(--miso-sp-12);
		overflow-x: auto;
		border-radius: var(--miso-radius-08);
		background: var(--miso-inp-filled);
		font: var(--miso-font-ui-12-reg);
		font-family: var(--miso-font-mono, monospace);
		white-space: pre;
	}

	.actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--miso-sp-08);
	}
</style>
