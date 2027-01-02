<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { Button, Calendar, EmptyState, Select, Label, Skeleton, Table, TextField, Tooltip, type SelectOption } from '#lib/ui/index.js';
	import { audit, members } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { AuditEvent } from '#lib/gen/werbot/v1/audit_pb.js';
	import { eventMSP } from '#lib/audit/details.js';
	import EventDrawer from '#lib/audit/EventDrawer.svelte';
	import Ago from '#lib/Ago.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import FilterMenu from '#lib/FilterMenu.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import Pager from '#lib/Pager.svelte';
	import { PAGE_SIZE, pageHref, pageParam } from '#lib/pager.js';
	import { dayStart, dayString } from '#lib/period.js';
	import { m } from '#lib/paraglide/messages.js';

	const keys = ['action', 'actor', 'from', 'to'] as const;
	type Filter = Record<(typeof keys)[number], string>;

	// the query string holds the filter, so a filtered view can be linked
	const query = $derived(Object.fromEntries(keys.map((k) => [k, page.url.searchParams.get(k) ?? ''])) as Filter);

	let form = $state({ action: '', actor: '' });
	let rangeStart = $state<Date | null>(null);
	let rangeEnd = $state<Date | null>(null);
	let list = $state<AuditEvent[]>([]);
	let total = $state(0);
	const pageNo = $derived(pageParam(page.url));
	let failed = $state(false);
	// Retry bumps it to re-run the load effect
	let attempt = $state(0);
	let loaded = $state(false);
	let actors = $state<SelectOption[]>([]);
	// ?id=<uuid> opens that event: other pages link to it; a row click opens another; anything else is ignored
	const linkedId = $derived(page.url.searchParams.get('id') ?? '');
	let selected = $derived(/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(linkedId) ? linkedId : '');

	const day = (v: string) => (v ? new Date(`${v}T00:00`) : null);

	const all = $derived({ value: '', label: m.audit_filter_actor_all() });

	// targets with a page of their own; a user target shows the login from the actor list
	const linked: Record<string, string> = { resource: '/resources/', session: '/activity/sessions/' };
	const login = (ev: AuditEvent) => (ev.targetType === 'user' ? actors.find((a) => a.value === ev.targetId)?.label : undefined);

	$effect(() => {
		form = { action: query.action, actor: query.actor };
		rangeStart = day(query.from);
		rangeEnd = day(query.to);
	});

	$effect(() => {
		void attempt;
		failed = false;
		let stale = false;
		const req = {
			action: query.action,
			actorUserId: query.actor,
			from: dayStart(query.from),
			to: dayStart(query.to, 1),
			page: pageNo,
			pageSize: PAGE_SIZE
		};
		audit.listEvents(req).then(
			(r) => {
				if (stale) return;
				({ events: list, total } = r);
				// a page past the last (rows gone or a stale link) falls back to the first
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

	onMount(() => {
		members.listMembers({}).then(
			(r) => (actors = r.members.flatMap((x) => (x.user ? [{ value: x.user.id, label: x.user.login }] : []))),
			failToast
		);
	});

	function apply() {
		const q = new URLSearchParams(Object.entries({ ...form, from: dayString(rangeStart), to: dayString(rangeEnd) }).filter(([, v]) => v));
		goto(`?${q}`, { replace: true, reset: false });
	}

	const activeFilters = $derived(keys.filter((k) => query[k]).length);

	function reset() {
		form = { action: '', actor: '' };
		rangeStart = rangeEnd = null;
		apply();
	}
</script>

{#snippet resetButton()}
	<Button scheme="g" variant="plain" size={28} iconLeft="close" onclick={reset}>{m.common_reset()}</Button>
{/snippet}

<PageHeader title={m.audit_title()}>
	{#snippet toolbar()}
		<FilterMenu active={activeFilters}>
			<TextField label={m.audit_filter_action()} placeholder={m.audit_filter_action_hint()} maxlength={64} bind:value={form.action} onchange={apply} />
			<Select label={m.audit_filter_actor()} options={[all, ...actors]} bind:value={form.actor} onchange={apply} />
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
		<EmptyState icon="report_detailed" title={m.audit_empty()}>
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
				{@const msp = eventMSP(ev.data)}
				<tr>
					<td>
						<!-- events without a user actor are the system's -->
						<CellLead icon="gear" avatar={ev.actorLogin || undefined}>
							<button class="row-name action" onclick={() => (selected = ev.id)}>{ev.action}</button>
							{#snippet sub()}{ev.actorLogin || ev.actorKind}{/snippet}
						</CellLead>
					</td>
					<td class="wrap">
						<span class="target">
							{#if ev.targetType}<Label variant="soft">{ev.targetType}</Label>{/if}
							{#if login(ev)}
								<bdi class="login">{login(ev)}</bdi>
							{:else if ev.targetId}
								<Tooltip text={ev.targetId}>
									{#if linked[ev.targetType]}
										<a class="id" href={`${linked[ev.targetType]}${ev.targetId}`}>…{ev.targetId.slice(-8)}</a>
									{:else}
										<span class="id">…{ev.targetId.slice(-8)}</span>
									{/if}
								</Tooltip>
							{/if}
							{#if msp}<span class="msp" title={msp}>{m.support_access_msp()}: <bdi>{msp}</bdi></span>{/if}
						</span>
					</td>
					<td class="muted"><Ago ts={ev.createdAt} /></td>
				</tr>
			{/each}
		</Table>
	{/if}
	<Pager {total} />
</PageBody>
<EventDrawer bind:id={selected} />

<style>
	/* an action is a short code: it stays whole beside a long target */
	.action {
		white-space: nowrap;
	}

	.target {
		display: inline-flex;
		align-items: center;
		gap: var(--miso-sp-08);
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	/* the one part of the line that may be long */
	.login {
		white-space: normal;
	}

	.msp {
		max-width: 200px;
		overflow: hidden;
		text-overflow: ellipsis;
	}

	.id {
		font-variant-numeric: tabular-nums;
		color: inherit;
	}

	a.id {
		color: var(--miso-txt-link);
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}
</style>
