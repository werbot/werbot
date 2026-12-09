<script lang="ts">
	import FormField from '#lib/FormField.svelte';
	import { kindFields, type StoreDraft } from './fields.js';

	// the auth_config fields of a kind other than vault, from its registry form (#lib/ext/secretstores); the secret is the form's
	let { draft = $bindable() }: { draft: StoreDraft } = $props();

	const fields = $derived(kindFields(draft.kind, draft.method).filter((f) => !f.secret));
</script>

{#each fields as f (f.key)}
	<FormField
		label={f.label()}
		bind:value={() => draft.config[f.key] ?? '', (v) => (draft.config[f.key] = v)}
		required={f.required}
		placeholder={f.placeholder}
		maxlength={1024}
		autocomplete="off"
		spellcheck="false"
	/>
{/each}
