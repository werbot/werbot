<script lang="ts">
	import { onMount } from 'svelte';
	import { invalidate } from '$app/navigation';
	import type { MessageInitShape } from '@bufbuild/protobuf';
	import { Button, SettingsCard, Skeleton, Toggle, toast } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import OptionCards from '#lib/OptionCards.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import LLMSettings from '#lib/settings/LLMSettings.svelte';
	import { settings } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { formatDays, formatDuration, parseDays, parseDuration } from '#lib/duration.js';
	import { parsePaths } from '#lib/policies/paths.js';
	import type { OrgSettings, OrgSettingsSchema } from '#lib/gen/werbot/v1/settings_pb.js';
	import { m } from '#lib/paraglide/messages.js';

	type DurationKey = 'cliSessionTtl' | 'cliSessionMax' | 'grantDefaultTtl' | 'grantMaxTtl' | 'requestPendingTtl' | 'commandApprovalTtl';
	type EnumKey = 'lockMode' | 'maskOutput';
	// one item per line in a textarea
	type ListKey = 'mcpAllowedClientDomains';
	// whole days; empty keeps recordings forever
	type DaysKey = 'recordingRetention';
	// plain text; llmApiKey is write-only, so its saved value is always empty
	type TextKey = 'llmBaseUrl' | 'llmModel' | 'llmApiKey';
	type Key = DurationKey | EnumKey | ListKey | DaysKey | TextKey;
	// min and max as the proto rules of OrgSettings set them
	type Field = { key: DurationKey; label: () => string; hint: () => string; min: string; max: string };

	const cliFields: Field[] = [
		{ key: 'cliSessionTtl', label: m.settings_cli_session_ttl, hint: m.settings_cli_session_ttl_hint, min: '1h', max: '720h' },
		{ key: 'cliSessionMax', label: m.settings_cli_session_max, hint: m.settings_cli_session_max_hint, min: '1d', max: '90d' }
	];
	const accessFields: Field[] = [
		{ key: 'grantDefaultTtl', label: m.settings_grant_default_ttl, hint: m.settings_grant_default_ttl_hint, min: '1s', max: '14d' },
		{ key: 'grantMaxTtl', label: m.settings_grant_max_ttl, hint: m.settings_grant_max_ttl_hint, min: '1m', max: '14d' },
		{ key: 'requestPendingTtl', label: m.settings_request_pending_ttl, hint: m.settings_request_pending_ttl_hint, min: '1m', max: '24h' },
		{ key: 'commandApprovalTtl', label: m.settings_command_approval_ttl, hint: m.settings_command_approval_ttl_hint, min: '30s', max: '1h' }
	];
	const fields = [...cliFields, ...accessFields];
	const keys: Key[] = [...fields.map((f) => f.key), 'lockMode', 'maskOutput', 'mcpAllowedClientDomains', 'recordingRetention', 'llmBaseUrl', 'llmModel', 'llmApiKey'];

	const lockModes = $derived([
		{ value: 'best_effort', label: m.settings_lock_mode_best_effort(), description: m.settings_lock_mode_best_effort_hint() },
		{ value: 'strict', label: m.settings_lock_mode_strict(), description: m.settings_lock_mode_strict_hint() }
	]);

	const maskModes = [
		{ value: 'agents', label: m.settings_mask_output_agents() },
		{ value: 'all', label: m.settings_mask_output_all() },
		{ value: 'none', label: m.settings_mask_output_none() }
	];

	// durations are edited as text ("12h", "30d"); saved holds what the server last returned
	let saved = $state({} as Record<Key, string>);
	let form = $state({} as Record<Key, string>);
	let loaded = $state(false);
	let failed = $state(false);
	let busy = $state(false);
	let llmConfigured = $state(false);

	// only the fields the person changed go into update_mask
	const changed = $derived(loaded ? keys.filter((k) => form[k] !== saved[k]) : []);
	const snake = (k: string) => k.replace(/[A-Z]/g, (c) => '_' + c.toLowerCase());
	const seconds = (s: string) => Number(parseDuration(s)?.seconds ?? 0);

	// a changed field outside its range says the range; the server checks the same bounds
	function fieldError(f: Field): string {
		if (form[f.key] === saved[f.key]) return '';
		const d = parseDuration(form[f.key]);
		if (!d) return m.common_duration_invalid();
		const s = Number(d.seconds);
		if (s < seconds(f.min) || s > seconds(f.max)) return m.settings_range({ min: f.min, max: f.max });
		if (f.key === 'grantDefaultTtl' && parseDuration(form.grantMaxTtl) && s > seconds(form.grantMaxTtl)) return m.settings_grant_default_ttl_over();
		return '';
	}
	const errors = $derived(
		loaded
			? {
					...Object.fromEntries(fields.map((f) => [f.key, fieldError(f)])),
					recordingRetention: form.recordingRetention !== saved.recordingRetention && !parseDays(form.recordingRetention) ? m.settings_recording_retention_invalid() : '',
					// a stored key never follows a new base URL and is never cleared implicitly: enter it again or press Clear key
					llmApiKey: llmConfigured && form.llmBaseUrl !== saved.llmBaseUrl && form.llmApiKey.trim() === '' ? m.settings_llm_api_key_needed() : ''
				}
			: ({} as Record<string, string>)
	);
	const invalid = $derived(Object.values(errors).some(Boolean));

	function show(s?: OrgSettings) {
		saved = {
			...Object.fromEntries(fields.map((f) => [f.key, formatDuration(s?.[f.key])])),
			lockMode: s?.lockMode || 'best_effort',
			maskOutput: s?.maskOutput || 'agents',
			mcpAllowedClientDomains: (s?.mcpAllowedClientDomains ?? []).join('\n'),
			recordingRetention: formatDays(s?.recordingRetention),
			llmBaseUrl: s?.llmBaseUrl ?? '',
			llmModel: s?.llmModel ?? '',
			llmApiKey: ''
		} as Record<Key, string>;
		form = { ...saved };
		llmConfigured = !!s?.llmConfigured;
	}

	async function load() {
		failed = false;
		try {
			show((await settings.getSettings({})).settings);
			loaded = true;
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	async function save(e: SubmitEvent) {
		e.preventDefault();
		if (invalid || changed.length === 0) return;
		const out: MessageInitShape<typeof OrgSettingsSchema> = {};
		for (const k of changed) {
			if (k === 'lockMode' || k === 'maskOutput') out[k] = form[k];
			else if (k === 'mcpAllowedClientDomains') out[k] = parsePaths(form[k]);
			else if (k === 'recordingRetention') out[k] = parseDays(form[k]) ?? undefined;
			else if (k === 'llmBaseUrl' || k === 'llmModel' || k === 'llmApiKey') out[k] = form[k].trim();
			else out[k] = parseDuration(form[k]) ?? undefined;
		}
		busy = true;
		try {
			const res = await settings.updateSettings({ settings: out, updateMask: { paths: changed.map(snake) } });
			show(res.settings);
			invalidate('app:features');
			toast({ tone: 'success', text: m.settings_saved() });
		} catch (err) {
			failToast(err);
		}
		busy = false;
	}

	onMount(load);
</script>

<!-- two fields per row: the even grid wraps the rest -->
{#snippet durations(list: Field[])}
	<FieldRow even>
		{#each list as f (f.key)}
			<FormField label={f.label()} hint={f.hint()} error={errors[f.key]} bind:value={form[f.key]} required />
		{/each}
	</FieldRow>
{/snippet}

<PageHeader title={m.settings_title()} />
<PageBody width={720}>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={4} />
	{:else}
		<form class="cards" onsubmit={save}>
			<SettingsCard icon="laptop" title={m.settings_cli_title()}>
				{@render durations(cliFields)}
			</SettingsCard>
			<SettingsCard icon="globe" title={m.settings_mcp_title()}>
				<FormField multiline label={m.settings_mcp_client_domains()} hint={m.settings_mcp_client_domains_hint()} bind:value={form.mcpAllowedClientDomains} />
			</SettingsCard>
			<SettingsCard icon="hourglass" title={m.settings_access_title()}>
				<div class="stack">
					{@render durations(accessFields)}
					<FilledSelect label={m.settings_mask_output()} options={maskModes} bind:value={form.maskOutput} />
					<p class="hint">{m.settings_mask_output_hint()}</p>
				</div>
			</SettingsCard>
			<SettingsCard icon="lock" title={m.settings_lock_mode()}>
				<OptionCards name="lock-mode" options={lockModes} bind:value={form.lockMode} />
			</SettingsCard>
			<LLMSettings
				bind:baseUrl={form.llmBaseUrl}
				bind:model={form.llmModel}
				bind:apiKey={form.llmApiKey}
				configured={llmConfigured}
				keyError={errors.llmApiKey}
				oncleared={(s) => {
					llmConfigured = !!s?.llmConfigured;
					invalidate('app:features');
				}}
			/>
			<SettingsCard icon="history" title={m.settings_recordings_title()}>
				<div class="stack">
					<Toggle
						bind:checked={() => form.recordingRetention === '', (v) => (form.recordingRetention = v ? '' : saved.recordingRetention || '30')}
					>
						<span class="tog">
							<span class="tog__label">{m.settings_recording_forever()}</span>
							<span class="hint">{m.settings_recording_forever_hint()}</span>
						</span>
					</Toggle>
					{#if form.recordingRetention !== ''}
						<FormField
							label={m.settings_recording_retention()}
							hint={m.settings_recording_retention_hint()}
							error={errors.recordingRetention}
							bind:value={form.recordingRetention}
							inputmode="numeric"
						/>
					{/if}
				</div>
			</SettingsCard>
			{#if changed.length > 0}
				<!-- one save for the page; it stays at the bottom of the work area while it scrolls -->
				<div class="bar" role="status">
					<span class="bar__note"><span class="bar__dot"></span>{m.settings_unsaved({ count: changed.length })}</span>
					<Button type="button" size={40} scheme="g" variant="plain" onclick={() => (form = { ...saved })}>{m.settings_discard()}</Button>
					<Button size={40} type="submit" variant="solid" disabled={invalid || busy}>{m.settings_save()}</Button>
				</div>
			{/if}
		</form>
	{/if}
</PageBody>

<style>
	.cards,
	.stack {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.cards {
		gap: var(--miso-sp-16);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.tog {
		display: flex;
		flex-direction: column;
	}

	.tog__label {
		font: var(--miso-font-ui-14-semi);
		color: var(--miso-txt-primary);
	}

	.bar {
		position: sticky;
		bottom: 16px;
		z-index: 1;
		display: flex;
		align-items: center;
		gap: var(--miso-sp-08);
		padding: 8px 8px 8px 16px;
		border-radius: var(--miso-radius-12);
		background: var(--miso-cont-top);
		box-shadow: var(--miso-shadow-cont-minor-outline), 0 8px 24px rgb(0 0 0 / 0.12);
	}

	.bar__note {
		display: inline-flex;
		align-items: center;
		gap: var(--miso-sp-08);
		margin-right: auto;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	.bar__dot {
		width: 8px;
		height: 8px;
		border-radius: 50%;
		background: var(--miso-hlt-invert);
	}
</style>
