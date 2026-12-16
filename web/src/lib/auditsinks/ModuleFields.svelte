<script lang="ts">
	import { Toggle } from '#lib/ui/index.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import { auditSinkFields } from '#lib/ext/audit-sinks.js';
	import { rows } from '#lib/fieldRows.js';
	import { shown, type AuditSinkField } from './fields.js';
	import { m } from '#lib/paraglide/messages.js';
	import type { SinkDraft } from './sink.js';

	interface Props {
		draft: SinkDraft;
		/** the stored sink's id, empty for a new sink: hint fields name it */
		sinkId: string;
		secretHint?: string;
	}

	let { draft = $bindable(), sinkId, secretHint }: Props = $props();

	// a module kind without fields (#lib/ext/audit-sinks) gets its config as JSON text
	const fields = $derived(auditSinkFields[draft.kind]);
	const text = (key: string) => {
		const v = draft.values[key];
		return Array.isArray(v) ? v.join(', ') : v === undefined || v === null ? '' : String(v);
	};
	const set = (key: string, v: unknown) => (draft.values = { ...draft.values, [key]: v });
</script>

{#snippet field(f: AuditSinkField)}
	{#if f.type === 'hint'}
		<p class="hint">{f.hint?.(sinkId) ?? f.label()}</p>
	{:else if f.secret}
		<!-- a textarea secret is a PEM: its lines must survive, as the syslog client certificate of the core -->
		<FormField
			label={f.label()}
			hint={secretHint}
			bind:value={draft.secret}
			multiline={f.type === 'textarea'}
			rows={3}
			type={f.type === 'textarea' ? undefined : 'password'}
			autocomplete="off"
			spellcheck="false"
			maxlength={16384}
		/>
	{:else if f.type === 'select'}
		<FilledSelect label={f.label()} options={(f.options ?? []).map((o) => ({ value: o, label: o }))} bind:value={() => text(f.key), (v) => set(f.key, v)} />
	{:else if f.type === 'switch'}
		<Toggle bind:checked={() => draft.values[f.key] === true, (v) => set(f.key, v)}>{f.label()}</Toggle>
	{:else}
		<FormField label={f.label()} bind:value={() => text(f.key), (v) => set(f.key, v)} multiline={f.type === 'textarea'} rows={3} spellcheck="false" />
	{/if}
{/snippet}

{#if fields}
	{#each rows(shown(fields, draft.values)) as row (row[0].key)}
		{#if row.length === 2}
			<FieldRow even>{@render field(row[0])}{@render field(row[1])}</FieldRow>
		{:else}
			{@render field(row[0])}
		{/if}
	{/each}
{:else}
	<FormField
		label={m.audit_export_config_json()}
		bind:value={draft.configJson}
		multiline
		rows={6}
		required
		maxlength={16384}
		spellcheck="false"
		placeholder={'{"url": "https://siem.example.com"}'}
	/>
	<FormField label={m.audit_export_secret_module()} hint={secretHint} bind:value={draft.secret} type="password" autocomplete="off" spellcheck="false" maxlength={16384} />
{/if}

<style>
	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
