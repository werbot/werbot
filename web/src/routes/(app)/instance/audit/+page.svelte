<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { Button, Calendar, EmptyState, Label, Skeleton, Table, TextField } from '#lib/ui/index.js';
	import { instance } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { AuditEvent } from '#lib/gen/werbot/v1/audit_pb.js';
	import Ago from '#lib/Ago.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import FilterMenu from '#lib/FilterMenu.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import Pager from '#lib/Pager.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { PAGE_SIZE, pageHref, pageParam } from '#lib/pager.js';
	import { dayStart, dayString } from '#lib/period.js';
	import { m } from '#lib/paraglide/messages.js';

	const keys = ['action', 'from', 'to'] as const;
	type Filter = Record<(typeof keys)[number], string>;

	// the query string holds the filter, so a filtered view can be linked
	const query = $derived(Object.fromEntries(keys.map((k) => [k, page.url.searchParams.get(k) ?? ''])) as Filter);
	const pageNo = $derived(pageParam(page.url));

	let action = $state('');
	let rangeStart = $state<Date | null>(null);
	let rangeEnd = $state<Date | null>(null);
	let list = $state<AuditEvent[]>([]);
	let next = $state(0);
	let failed = $state(false);
	// Retry bumps it to re-run the load effect
	let attempt = $state(0);
	let loaded = $state(false);

	const day = (v: string) => (v ? new Date(`${v}T00:00`) : null);
	// the event's data in one line: the organization's name, the deleted address, the licence
	const details = (ev: AuditEvent) => Object.entries(ev.data ?? {}).map(([k, v]) => `${k}: ${typeof v === 'string' ? v : JSON.stringify(v)}`).join(' · ');

	$effect(() => {
		action = query.action;
		rangeStart = day(query.from);
		rangeEnd = day(query.to);
	});

	$effect(() => {
		void attempt;
		let stale = false;
		const req = { action: query.action, from: dayStart(query.from), to: dayStart(query.to, 1), page: pageNo, pageSize: PAGE_SIZE };
		instance.listInstanceAudit(req).then(
			(r) => {
				if (stale) return;
				({ events: list, nextPage: next } = r);
				// a page past the last (a stale link) falls back to the first
				if (list.length === 0 && pageNo > 1) goto(pageHref(page.url, 1), { replace: true, reset: false });
				failed = false;
				loaded = true;
			},
			(e) => {
				if (stale) return;
				failed = true;
				failToast(e);
			}
		);
		return () => (stale = true);
	});

	function apply() {
		const q = new URLSearchParams(Object.entries({ action, from: dayString(rangeStart), to: dayString(rangeEnd) }).filter(([, v]) => v));
		goto(`?${q}`, { replace: true, reset: false });
	}

	const activeFilters = $derived(keys.filter((k) => query[k]).length);

	function reset() {
		action = '';
		rangeStart = rangeEnd = null;
		apply();
	}
</script>

{#snippet resetButton()}
	<Button scheme="g" variant="plain" size={28} iconLeft="close" onclick={reset}>{m.common_reset()}</Button>
{/snippet}

<PageHeader title={m.instance_audit_title()}>
	{#snippet toolbar()}
		<FilterMenu active={activeFilters}>
			<TextField label={m.audit_filter_action()} placeholder={m.instance_audit_filter_hint()} maxlength={64} bind:value={action} onchange={apply} />
			{#snippet calendar()}
				<Calendar range bind:value={rangeStart} bind:endValue={rangeEnd} onselect={apply} />
			{/snippet}
			{#snippet footer()}{#if activeFilters > 0}{@render resetButton()}{/if}{/snippet}
		</FilterMenu>
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={() => attempt++} />
	{:else if !loaded}
		<Skeleton variant="text" lines={6} />
	{:else if list.length === 0}
		<EmptyState icon="notepad" title={m.audit_empty()}>
			{#snippet actions()}{#if activeFilters > 0}{@render resetButton()}{/if}{/snippet}
		</EmptyState>
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.audit_col_action()}</th>
				<th>{m.audit_col_target()}</th>
				<th>{m.audit_col_time()}</th>
			{/snippet}
			{#each list as ev (ev.id)}
				<tr>
					<td>
						<!-- events without a user actor are the system's -->
						<CellLead icon="gear" avatar={ev.actorLogin || undefined}>
							<span class="action">{ev.action}</span>
							{#snippet sub()}{ev.actorLogin || ev.actorKind}{/snippet}
						</CellLead>
					</td>
					<td>
						<span class="target">
							{#if ev.targetType}<Label variant="soft">{ev.targetType}</Label>{/if}
							<span>{details(ev)}</span>
						</span>
					</td>
					<td class="muted"><Ago ts={ev.createdAt} /></td>
				</tr>
			{/each}
		</Table>
	{/if}
	<Pager {next} />
</PageBody>

<style>
	.action {
		font-weight: 600;
	}

	.target {
		display: inline-flex;
		align-items: center;
		gap: var(--miso-sp-08);
		color: var(--miso-txt-secondary);
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}
</style>
