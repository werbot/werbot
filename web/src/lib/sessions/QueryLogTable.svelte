<script lang="ts">
	import { onMount } from 'svelte';
	import { Badge, Banner, Button, FilledField, Skeleton, Table, Toggle, toast } from '#lib/ui/index.js';
	import { failToast, recordingError } from '#lib/errors.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FieldRow from '#lib/FieldRow.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import {
		decisionTone,
		distinct,
		entryText,
		fileColumns,
		filterQueryLog,
		httpColumns,
		httpDetails,
		parseQueryLog,
		queryLogPage,
		verifiedBanner,
		QUERYLOG_PAGE,
		type QueryLogEntry
	} from './querylog.js';

	let { src }: { src: string } = $props();

	let entries = $state<QueryLogEntry[]>([]);
	let invalid = $state(0);
	let tone = $state<ReturnType<typeof verifiedBanner>>();
	let loading = $state(true);
	let failed = $state(false);

	let kind = $state('');
	let decision = $state('');
	let text = $state('');
	let errorsOnly = $state(false);
	let shown = $state(QUERYLOG_PAGE);
	let open = $state<number>();

	// an SFTP session logs file operations, a site session http requests: their own columns
	const files = $derived(entries.some((e) => e.kind === 'file'));
	const http = $derived(!files && entries.some((e) => e.method !== undefined));
	const filtered = $derived(filterQueryLog(entries, { kind, decision, text, errorsOnly }));
	const page = $derived(queryLogPage(filtered, shown));
	const detailLabels = {
		query: m.querylog_col_query,
		body: m.querylog_col_body,
		user: m.querylog_impersonated_user,
		uid: m.querylog_impersonated_uid,
		groups: m.querylog_impersonated_groups,
		approval: m.querylog_approval
	};
	const choices = (key: 'kind' | 'decision') => [{ value: '', label: m.querylog_filter_all() }, ...distinct(entries, key).map((v) => ({ value: v, label: v }))];

	async function load() {
		failed = false;
		loading = true;
		let r: Response | undefined;
		try {
			r = await fetch(src, { credentials: 'same-origin' });
			if (!r.ok) throw new Error(String(r.status));
			const body = await r.text(); // a broken body must not show "verified"
			({ entries, invalid } = parseQueryLog(body));
			tone = verifiedBanner(r.headers.get('X-Werbot-Recording-Verified'));
		} catch {
			failed = true;
			failToast(await recordingError(r));
		} finally {
			loading = false;
		}
	}

	onMount(load);

	async function copy(value: string) {
		try {
			await navigator.clipboard.writeText(value);
			toast({ tone: 'success', text: m.ca_copied() });
		} catch {
			failToast(m.host_tokens_copy_failed());
		}
	}

	// a changed filter starts again from the first page
	function refilter(set: () => void) {
		set();
		shown = QUERYLOG_PAGE;
		open = undefined;
	}
</script>

{#snippet clamp(i: number, text: string)}
	<button type="button" class={['sql', open !== i && 'sql--clamp']} aria-expanded={open === i} onclick={() => (open = open === i ? undefined : i)}>{text}</button>
{/snippet}

{#if failed}
	<LoadFailed onretry={load} />
{:else if loading}
	<Skeleton variant="rect" height={240} />
{:else}
	{#if tone}
		<Banner tone={tone}>{tone === 'success' ? m.sessions_recording_verified() : m.sessions_recording_failed()}</Banner>
	{/if}
	{#if invalid > 0}<Banner tone="info">{m.querylog_invalid({ count: invalid })}</Banner>{/if}
	<div class="filters">
		<FieldRow even>
			<FilledSelect label={m.querylog_filter_kind()} options={choices('kind')} value={kind} onchange={(v) => refilter(() => (kind = v))} />
			<FilledSelect label={m.querylog_filter_decision()} options={choices('decision')} value={decision} onchange={(v) => refilter(() => (decision = v))} />
		</FieldRow>
		<FilledField label={m.querylog_filter_text()} value={text} oninput={(e) => refilter(() => (text = e.currentTarget.value))} />
		<Toggle checked={errorsOnly} onchange={(e) => refilter(() => (errorsOnly = e.currentTarget.checked))}>{m.querylog_errors_only()}</Toggle>
	</div>
	{#if page.visible.length === 0}
		<p>{m.querylog_empty()}</p>
	{:else}
		<div class="scroll">
			<Table>
				{#snippet header()}
					<th>{m.querylog_col_time()}</th>
					{#if files}
						<th>{m.querylog_op()}</th>
						<th>{m.querylog_paths()}</th>
						<th>{m.querylog_bytes()}</th>
						<th>{m.querylog_sha256()}</th>
					{:else if http}
						<th>{m.querylog_col_method()}</th>
						<th>{m.querylog_col_status()}</th>
						<th>{m.querylog_col_path()}</th>
						<th>{m.querylog_col_frames()}</th>
					{:else}
						<th>{m.querylog_col_kind()}</th>
						<th>{m.querylog_col_text()}</th>
						<th>{m.querylog_col_db()}</th>
						<th>{m.querylog_col_rows()}</th>
					{/if}
					<th>{m.querylog_col_ms()}</th>
					<th>{m.querylog_col_decision()}</th>
					<th>{m.querylog_col_error()}</th>
				{/snippet}
				{#each page.visible as e, i (i)}
					<tr>
						<td>{e.t.toFixed(3)}</td>
						{#if files}
							{@const f = fileColumns(e)}
							<td>{f.op}</td>
							<td class="text">{@render clamp(i, f.paths)}</td>
							<td>{f.bytes}</td>
							<td class="sha">
								{#if e.sha256}
									<code title={e.sha256}>{f.sha256}</code>
									<Button scheme="g" variant="ghost" size={28} icon="content_copy" aria-label={m.ca_copy()} onclick={() => copy(e.sha256!)} />
								{/if}
							</td>
						{:else if http}
							{@const h = httpColumns(e)}
							<td>{h.method}</td>
							<td>{h.status}</td>
							<td class="text">
								<!-- the line of the start of an answer without an end: a watch, followed logs or a port forward -->
								{#if e.kind === 'stream_start'}<Badge tone="ghost">{m.querylog_stream_start()}</Badge>{/if}
								{@render clamp(i, h.path)}
								{#if open === i}
									{#each httpDetails(e) as d (d.key)}
										<div class="more">{detailLabels[d.key]()}: <code>{d.text}</code></div>
									{/each}
								{/if}
							</td>
							<td>{h.frames}</td>
						{:else}
							<td>{e.kind}</td>
							<td class="text">
								{@render clamp(i, entryText(e))}
								{#if open === i}
									{#if e.statement}<div class="more"><code>{e.statement}</code></div>{/if}
									{#if e.params?.length}<div class="more">{m.querylog_params()}: <code>{e.params.join(', ')}</code></div>{/if}
									{#if e.tables?.length}<div class="more">{m.querylog_tables()}: <code>{e.tables.join(', ')}</code></div>{/if}
								{/if}
							</td>
							<td>{e.db ?? ''}</td>
							<td>{e.rows ?? ''}</td>
						{/if}
						<td>{e.duration_us === undefined ? '' : (e.duration_us / 1000).toFixed(2)}</td>
						<td>
							{#if (files || http) && e.decision}<Badge tone={decisionTone(e.decision)}>{e.decision}</Badge>{:else}{e.decision ?? ''}{/if}
						</td>
						<td class="err">{e.error ?? ''}</td>
					</tr>
				{/each}
			</Table>
		</div>
		{#if page.rest > 0}
			<div><Button size={40} scheme="g" variant="plain" onclick={() => (shown += QUERYLOG_PAGE)}>{m.querylog_show_more({ count: page.rest })}</Button></div>
		{/if}
	{/if}
{/if}

<style>
	.filters {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.scroll {
		overflow-x: auto;
	}

	.text {
		min-width: 160px;
		max-width: 320px;
	}

	.sha {
		white-space: nowrap;
	}

	.sha code {
		font-family: var(--miso-font-mono);
		font-size: 12px;
	}

	.err {
		min-width: 120px;
		overflow-wrap: anywhere;
	}

	.sql {
		all: unset;
		display: block;
		cursor: pointer;
		font-family: var(--miso-font-mono);
		font-size: 12px;
		overflow-wrap: anywhere;
		white-space: pre-wrap;
	}

	.sql--clamp {
		overflow: hidden;
		white-space: nowrap;
		text-overflow: ellipsis;
	}

	.sql:focus-visible {
		outline: 2px solid var(--miso-line-accent, currentColor);
	}

	.more {
		font-size: 12px;
		margin-top: var(--miso-sp-04, 4px);
		overflow-wrap: anywhere;
	}
</style>
