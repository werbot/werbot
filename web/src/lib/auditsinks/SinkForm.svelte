<script lang="ts">
	import { page } from '$app/state';
	import { Banner, Checkbox, Toggle } from '#lib/ui/index.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import type { AuditSinkKind } from '#lib/gen/werbot/v1/audit_pb.js';
	import { auditSinkKindLabels } from '#lib/ext/audit-sinks.js';
	import { m } from '#lib/paraglide/messages.js';
	import ModuleFields from './ModuleFields.svelte';
	import { CATEGORIES, formatsFor, isCore, maxOctetsValid, offeredKinds, withKind, type SinkDraft } from './sink.js';

	interface Props {
		/** the form element id: the drawer footer submits it */
		id: string;
		draft: SinkDraft;
		/** every registered kind (ListSinkKinds) */
		kinds: AuditSinkKind[];
		/** the stored sink's id; empty for a new sink. Its kind is fixed */
		sinkId: string;
		/** a secret is stored: an empty field keeps it */
		hasSecret: boolean;
		/** the sink's kind is gone, unlicensed or expired: nothing can be changed */
		locked: boolean;
		onsubmit: () => void;
	}

	let { id, draft = $bindable(), kinds, sinkId, hasSecret, locked, onsubmit }: Props = $props();

	// a module kind without a label (#lib/ext/audit-sinks) shows its name
	const kindLabels: Record<string, () => string> = {
		...auditSinkKindLabels,
		webhook: m.audit_export_kind_webhook,
		syslog: m.audit_export_kind_syslog,
		otlp: m.audit_export_kind_otlp
	};
	// leef has no label of its own: the format in capitals
	const formatLabels: Record<string, () => string> = {
		ocsf: m.audit_export_format_ocsf,
		native: m.audit_export_format_native,
		cef: m.audit_export_format_cef
	};
	const categoryLabels: Record<string, () => string> = {
		audit: m.audit_export_category_audit,
		sessions: m.audit_export_category_sessions,
		queries: m.audit_export_category_queries,
		tool_calls: m.audit_export_category_tool_calls
	};
	const secretLabels: Record<string, () => string> = {
		webhook: m.audit_export_secret_webhook,
		syslog: m.audit_export_secret_syslog,
		otlp: m.audit_export_secret_otlp
	};

	// unlicensed kinds are hidden; a stored sink keeps showing its own kind
	const kindOptions = $derived(
		[...new Set([...offeredKinds(kinds, page.data.features).map((k) => k.kind), draft.kind])].map((k) => ({ value: k, label: kindLabels[k]?.() ?? k }))
	);
	const formats = $derived(
		[...new Set([...formatsFor(kinds, draft.kind), draft.format])].filter(Boolean).map((f) => ({ value: f, label: formatLabels[f]?.() ?? f.toUpperCase() }))
	);
	const secretHint = $derived(
		hasSecret
			? isCore(draft.kind)
				? m.audit_export_secret_keep()
				: `${m.audit_export_secret_keep()} ${m.audit_export_secret_again()}`
			: draft.kind === 'webhook'
				? m.audit_export_secret_webhook_hint()
				: draft.kind === 'otlp'
					? m.audit_export_secret_otlp_hint()
					: undefined
	);

	let octetsError = $state('');
	let categoriesError = $state('');

	function toggleCategory(c: string, on: boolean) {
		draft.categories = on ? [...draft.categories, c] : draft.categories.filter((x) => x !== c);
	}

	function submit(e: SubmitEvent) {
		e.preventDefault();
		octetsError = draft.kind === 'syslog' && !maxOctetsValid(draft.maxOctets) ? m.audit_export_max_octets_invalid() : '';
		categoriesError = draft.categories.length ? '' : m.audit_export_categories_required();
		if (!octetsError && !categoriesError) onsubmit();
	}
</script>

<form {id} onsubmit={submit}>
	{#if locked}<Banner tone="warning">{m.audit_export_kind_unlicensed()}</Banner>{/if}
	<fieldset class="all" disabled={locked}>
		<FormField label={m.audit_export_name()} hint={m.audit_export_name_hint()} bind:value={draft.name} required maxlength={63} pattern="[a-z0-9][a-z0-9\-]*" />
		<FieldRow even>
			<FilledSelect label={m.audit_export_kind()} options={kindOptions} disabled={!!sinkId && !locked} bind:value={() => draft.kind, (k) => (draft = withKind(draft, k, kinds))} />
			<FilledSelect label={m.audit_export_format()} options={formats} bind:value={draft.format} />
		</FieldRow>

		<fieldset>
			<legend>{m.audit_export_categories()}</legend>
			<div class="checks">
				{#each CATEGORIES as c (c)}
					<Checkbox checked={draft.categories.includes(c)} onchange={(e) => toggleCategory(c, e.currentTarget.checked)}>{categoryLabels[c]()}</Checkbox>
				{/each}
			</div>
			{#if categoriesError}<p class="error">{categoriesError}</p>{/if}
		</fieldset>

		{#if draft.kind === 'syslog'}
			<FieldRow even>
				<FormField label={m.audit_export_address()} hint={m.audit_export_address_hint()} bind:value={draft.address} required maxlength={255} placeholder="siem.example.com:6514" />
				<FormField label={m.audit_export_max_octets()} hint={m.audit_export_max_octets_hint()} error={octetsError} bind:value={draft.maxOctets} inputmode="numeric" />
			</FieldRow>
			<Toggle bind:checked={draft.tls}>{m.audit_export_tls()}</Toggle>
			{#if !draft.tls}<p class="hint">{m.audit_export_tls_hint()}</p>{/if}
		{:else if !isCore(draft.kind)}
			<ModuleFields bind:draft {sinkId} {secretHint} />
		{:else}
			<FormField
				label={m.audit_export_url()}
				hint={draft.kind === 'otlp' ? m.audit_export_url_otlp_hint() : m.audit_export_url_webhook_hint()}
				bind:value={draft.url}
				type="url"
				required
				maxlength={2048}
				placeholder="https://siem.example.com/werbot"
			/>
		{/if}
		{#if isCore(draft.kind)}
			<FieldRow even>
				<FormField label={m.audit_export_ca_pem()} hint={m.audit_export_ca_pem_hint()} bind:value={draft.caPem} multiline rows={3} spellcheck="false" placeholder="-----BEGIN CERTIFICATE-----" />
				<FormField
					label={secretLabels[draft.kind]()}
					hint={secretHint}
					bind:value={draft.secret}
					multiline={draft.kind !== 'webhook'}
					rows={3}
					type={draft.kind === 'webhook' ? 'password' : undefined}
					autocomplete="off"
					spellcheck="false"
					maxlength={16384}
				/>
			</FieldRow>
		{/if}
		<Toggle bind:checked={draft.enabled}>{m.audit_export_enabled()}</Toggle>
	</fieldset>
</form>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	fieldset {
		display: flex;
		min-width: 0;
		flex-direction: column;
		gap: var(--miso-sp-08);
		margin: 0;
		padding: 0;
		border: 0;
	}

	.all {
		gap: var(--miso-sp-12);
	}

	/* the controls' own disabled look, once for the whole form (the kind select is not dimmed twice) */
	.all:disabled {
		opacity: 0.6;
	}

	legend {
		padding: 0;
		margin-bottom: var(--miso-sp-08);
		font: var(--miso-font-ui-13-semi);
	}

	.checks {
		display: flex;
		flex-wrap: wrap;
		gap: var(--miso-sp-08) var(--miso-sp-24);
	}

	.hint,
	.error {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.error {
		color: var(--miso-txt-alert-major);
	}
</style>
