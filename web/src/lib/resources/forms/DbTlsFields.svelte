<script lang="ts">
	import type { Snippet } from 'svelte';
	import { Banner } from '#lib/ui/index.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';

	/** the TLS mode select, its plain-text warning and the CA field of a database form; `children` sit beside the select */
	let { mode = $bindable('verify-full'), caPem = $bindable(''), children }: { mode?: string; caPem?: string; children?: Snippet } = $props();

	const options = [
		{ value: 'verify-full', label: m.resources_postgres_ssl_verify_full() },
		{ value: 'verify-ca', label: m.resources_postgres_ssl_verify_ca() },
		{ value: 'disable', label: m.resources_postgres_ssl_disable() }
	];
</script>

<FieldRow even>
	{#if children}{@render children()}{/if}
	<FilledSelect label={m.resources_postgres_sslmode()} {options} bind:value={mode} />
</FieldRow>
{#if mode === 'disable'}
	<Banner tone="warning">{m.resources_postgres_ssl_disable_warning()}</Banner>
{:else}
	<FormField
		label={mode === 'verify-ca' ? m.resources_postgres_ca_pem_required() : m.resources_postgres_ca_pem()}
		bind:value={caPem}
		required={mode === 'verify-ca'}
		multiline
		rows={3}
		spellcheck="false"
		placeholder="-----BEGIN CERTIFICATE-----"
	/>
{/if}
