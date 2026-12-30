<script lang="ts">
	import { Button, Modal } from '#lib/ui/index.js';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import type { OrgDomain } from '#lib/gen/werbot/v1/organization_pb.js';
	import { txtRecord } from './domains.js';
	import { m } from '#lib/paraglide/messages.js';

	// the TXT record of a domain to copy into the DNS zone; the browser never looks it up, the server does on Verify
	let { domain, onverify, onclose }: { domain: OrgDomain | null; onverify: (d: OrgDomain) => void; onclose: () => void } = $props();

	const record = $derived(domain ? txtRecord(domain) : null);
</script>

<Modal open={domain !== null} {onclose} title={domain ? `${m.domains_record()}: ${domain.domain}` : m.domains_record()} width={560}>
	{#if record}
		<div class="record">
			<p class="hint">{m.domains_record_hint()}</p>
			<span class="label">{m.domains_record_name()}</span>
			<CopyKey line value={record.name} />
			<span class="label">{m.domains_record_value()}</span>
			<CopyKey line value={record.value} />
		</div>
	{/if}
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={onclose}>{m.domains_done()}</Button>
		<Button size={40} variant="solid" onclick={() => domain && onverify(domain)}>{m.domains_verify()}</Button>
	{/snippet}
</Modal>

<style>
	.record {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.hint {
		margin: 0 0 var(--miso-sp-08);
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	.label {
		font: var(--miso-font-ui-12-semi);
		color: var(--miso-txt-secondary);
	}
</style>
