<script lang="ts">
	import { onMount } from 'svelte';
	import { timestampFromDate } from '@bufbuild/protobuf/wkt';
	import { invalidate } from '$app/navigation';
	import { page } from '$app/state';
	import { EmptyState, Segmented, SettingsCard, Skeleton, Table } from '#lib/ui/index.js';
	import { usage } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { fmtDay } from '#lib/format.js';
	import type { GetUsageResponse } from '#lib/gen/werbot/v1/usage_pb.js';
	import CellLead from '#lib/CellLead.svelte';
	import DashCounters from '#lib/dashboard/DashCounters.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { limitLabel, limitRows, period } from '#lib/limits.js';
	import { m } from '#lib/paraglide/messages.js';

	const periods = ['30', '90', '365'].map((days) => ({ value: days, label: m.usage_period_days({ days }) }));

	let days = $state('30');
	let report = $state.raw<GetUsageResponse>();
	let failed = $state(false);
	// Retry bumps it to re-run the load effect
	let attempt = $state(0);
	const limits = $derived(limitRows(page.data.features));

	// the limits and the banners come from the layout's GetFeatures: as fresh as the numbers
	onMount(() => void invalidate('app:features'));

	// reloads on a period change; a superseded answer is dropped
	$effect(() => {
		void attempt;
		// no numbers of an earlier period stand under the selected one
		report = undefined;
		failed = false;
		let stale = false;
		const { from, to } = period(new Date(), Number(days));
		usage.getUsage({ from: timestampFromDate(from), to: timestampFromDate(to) }).then(
			(r) => {
				if (stale) return;
				report = r;
			},
			(e) => {
				if (stale) return;
				failed = true;
				failToast(e);
			}
		);
		return () => (stale = true);
	});
</script>

<PageHeader title={m.settings_usage_title()}>
	{#snippet toolbar()}
		<Segmented size={32} options={periods} bind:value={days} />
	{/snippet}
</PageHeader>
<PageBody width={960}>
	{#if failed}
		<LoadFailed onretry={() => attempt++} />
	{:else if !report}
		<Skeleton variant="text" lines={6} />
	{:else}
		<div class="numbers">
			<DashCounters
				counters={[
					{ loading: false, value: String(report.humans), label: limitLabel('active_humans') },
					{ loading: false, value: String(report.agents), label: limitLabel('active_agents') }
				]}
			/>
		</div>
		<p class="hint">{m.settings_usage_hint()}<br />{m.settings_usage_places()}</p>
		<!-- an unknown plan has no card, so nothing reads Unlimited about limits nobody could read -->
		{#if limits.length}
			<SettingsCard icon="speed" title={m.usage_limits_title()}>
				<Table>
					{#snippet header()}
						<th>{m.usage_col_limit()}</th>
						<th>{m.usage_col_value()}</th>
					{/snippet}
					{#each limits as l (l.label)}
						<tr>
							<td>{l.label}</td>
							<td>{l.value}</td>
						</tr>
					{/each}
				</Table>
			</SettingsCard>
		{/if}
		{#if report.subjects.length === 0}
			<EmptyState icon="bar_chart" title={m.usage_empty()} />
		{:else}
			<Table>
				{#snippet header()}
					<th>{m.usage_col_name()}</th>
					<th>{m.usage_col_kind()}</th>
					<th>{m.usage_col_last_day()}</th>
				{/snippet}
				{#each report.subjects as s (s.kind + s.id)}
					<tr>
						<td><CellLead icon={s.kind === 'agent' ? 'sparkle' : 'person'}>{s.name || s.id}</CellLead></td>
						<td class="muted">{s.kind === 'agent' ? m.usage_kind_agent() : m.usage_kind_human()}</td>
						<!-- a day of UTC: the time zone of the browser must not move it -->
						<td class="muted">{fmtDay(timestampFromDate(new Date(s.lastDay)), undefined, 'UTC')}</td>
					</tr>
				{/each}
			</Table>
		{/if}
	{/if}
</PageBody>

<style>
	/* the body spaces the pill and sets its width, not the dashboard */
	.numbers :global(.pills) {
		margin: 0;
		max-width: none;
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}
</style>
