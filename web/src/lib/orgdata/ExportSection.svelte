<script lang="ts">
	import { onMount } from 'svelte';
	import { Badge, Button, EmptyState, Icon, Modal, SettingsCard, Skeleton, Table } from '#lib/ui/index.js';
	import { bytes, fmtShort } from '#lib/format.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { ExportList } from '#lib/orgdata/exportList.svelte.js';
	import { exportLink, exportStatus } from '#lib/orgdata/exports.js';
	import { m } from '#lib/paraglide/messages.js';
	import '#lib/supportaccess/tall-window.css';

	let { model }: { model: ExportList } = $props();

	onMount(() => model.open());

	function download(e: MouseEvent, id: string) {
		e.preventDefault();
		void model.download(id);
	}

	// an owner may have left the organization or be deleted since
	const requester = (id: string) => model.logins && (model.logins[id] ?? m.orgdata_export_former_member());
</script>

<SettingsCard icon="archive" title={m.orgdata_export_title()}>
	<div class="stack">
		<p>{m.orgdata_export_intro()}</p>
		{#if model.failed}
			<LoadFailed onretry={model.load} />
		{:else if !model.loaded}
			<Skeleton variant="text" lines={3} />
		{:else}
			{#if model.closed}<p class="hint">{model.closed}</p>{/if}
			{#if model.list.length === 0}
				<EmptyState icon="archive" title={m.orgdata_export_empty()} />
			{:else}
				<div class="scroll">
					<Table>
						{#snippet header()}
							<th>{m.orgdata_export_col_started()}</th>
							<th>{m.orgdata_export_col_status()}</th>
							<th>{m.orgdata_export_col_size()}</th>
							<th>{m.orgdata_export_col_until()}</th>
							<th></th>
						{/snippet}
						{#each model.list as x (x.id)}
							{@const status = exportStatus(x, model.list)}
							{@const link = exportLink(x)}
							{@const by = requester(x.requestedBy)}
							<tr>
								<td class="muted wrap">
									{fmtShort(x.createdAt)}
									{#if by}<div class="hint">{m.orgdata_export_by({ who: by })}</div>{/if}
								</td>
								<!-- a change of the status is read out -->
								<td class="status wrap" aria-live="polite">
									<Badge tone={status.tone}>{status.label}</Badge>
									{#if status.detail}<div class="hint">{status.detail}</div>{/if}
								</td>
								<td class="muted">{x.bytes > 0n ? bytes(x.bytes) : '—'}</td>
								<td class="muted">{x.replacedBy ? '—' : fmtShort(x.expiresAt)}</td>
								<td class="end">
									{#if link}
										<a href={link} download onclick={(e) => download(e, x.id)} aria-label={m.orgdata_export_download_of({ time: fmtShort(x.createdAt) })}>
											<Icon name="download" size={20} />{m.orgdata_export_download()}
										</a>
									{/if}
								</td>
							</tr>
						{/each}
					</Table>
				</div>
				{#if model.list.some(exportLink)}<p class="hint">{m.orgdata_export_download_hint()}</p>{/if}
			{/if}
		{/if}
	</div>
</SettingsCard>

<Modal bind:open={model.asking} title={m.orgdata_export_start()}>
	<div class="tall-window">
		<p>{m.orgdata_export_has()}</p>
		<p>{m.orgdata_export_has_not()} {m.orgdata_export_typed()}</p>
		<p>{m.orgdata_export_rules()} {#if model.list.some(exportLink)}{m.orgdata_export_replaces()}{/if}</p>
	</div>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (model.asking = false)}>{m.common_cancel()}</Button>
		<Button size={40} variant="solid" onclick={model.start}>{m.orgdata_export_start()}</Button>
	{/snippet}
</Modal>

<style>
	.stack {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.stack p {
		margin: 0;
	}

	.hint {
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	/* a narrow screen scrolls the table, not the page */
	.scroll {
		overflow-x: auto;
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	.status {
		min-width: 200px;
	}

	.end {
		text-align: right;
	}

	a {
		display: inline-flex;
		align-items: center;
		gap: var(--miso-sp-04);
		height: 40px;
		font-weight: 600;
		color: var(--miso-txt-link);
		text-decoration: none;
	}
</style>
