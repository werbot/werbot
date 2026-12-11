<script lang="ts">
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import { rows } from '#lib/fieldRows.js';
	import { kindFields, withConfig, type StoreDraft, type StoreField } from './fields.js';

	// the auth_config fields of a kind other than vault, from its registry form (#lib/ext/secretstores); the secret is the form's.
	// Two consecutive half fields share a row; a value the address template uses moves an address that still follows it.
	let { draft = $bindable() }: { draft: StoreDraft } = $props();

	const fields = $derived(kindFields(draft.kind, draft.method).filter((f) => !f.secret));
</script>

{#snippet field(f: StoreField)}
	<FormField
		label={f.label()}
		bind:value={() => draft.config[f.key] ?? '', (v) => (draft = withConfig(draft, f.key, v))}
		required={f.required}
		placeholder={f.placeholder}
		maxlength={1024}
		autocomplete="off"
		spellcheck="false"
	/>
{/snippet}

{#each rows(fields) as row (row[0].key)}
	{#if row.length === 2}
		<FieldRow even>{@render field(row[0])}{@render field(row[1])}</FieldRow>
	{:else}
		{@render field(row[0])}
	{/if}
{/each}
