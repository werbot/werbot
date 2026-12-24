<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { Button, EmptyState, Skeleton, Table, Tabs, type TabOption } from '#lib/ui/index.js';
	import CellLead from '#lib/CellLead.svelte';
	import type { SupportAccessRequest } from '#lib/gen/werbot/v1/support_access_pb.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { tabOf, timeLabel, type SupportTab } from '#lib/support-access.js';
	import { MyRequests } from '#lib/supportaccess/mine.svelte.js';
	import RequestCells from '#lib/supportaccess/RequestCells.svelte';
	import RequestForm from '#lib/supportaccess/RequestForm.svelte';
	import { activeTab, tabLinks } from '#lib/tabs.js';
	import { m } from '#lib/paraglide/messages.js';

	const BASE = '/instance/support-access';
	const model = new MyRequests();
	let asking = $state(false);

	const count = (tab: SupportTab) => model.requests.filter((r) => tabOf(r.status) === tab).length;
	const tabOptions = $derived<TabOption[]>([
		{ value: 'pending', label: m.support_access_pending(), count: count('pending') },
		{ value: 'active', label: m.support_access_active(), count: count('active') },
		{ value: 'history', label: m.support_access_history() }
	]);
	const tab = $derived(activeTab(page.url, tabOptions) as SupportTab);
	const rows = $derived(model.requests.filter((r) => tabOf(r.status) === tab));

	// an emergency access is active at once, any other request waits
	const sent = (r: SupportAccessRequest) => goto(tabLinks(BASE, tabOptions).find((o) => o.value === tabOf(r.status))!.href!);

	onMount(model.load);
</script>

<PageHeader title={m.support_access_mine()}>
	{#snippet toolbar()}
		<Button size={40} variant="solid" iconLeft="plus" onclick={() => (asking = true)}>{m.support_access_request()}</Button>
	{/snippet}
	{#snippet tabs()}
		<Tabs options={tabLinks(BASE, tabOptions)} value={tab} />
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if model.failed}
		<LoadFailed onretry={model.load} />
	{:else if !model.loaded}
		<Skeleton variant="text" lines={6} />
	{:else if rows.length === 0}
		<EmptyState icon="support_email" title={m.support_access_none_mine()} />
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.support_access_organization()}</th>
				<th>{m.requests_reason()}</th>
				<th>{m.members_role()}</th>
				<th>{m.requests_duration()}</th>
				<th>{m.requests_status()}</th>
				<th>{timeLabel(tab)}</th>
				<th></th>
			{/snippet}
			{#each rows as r (r.id)}
				<tr>
					<td>
						<div class="org">
							<CellLead icon="office">
								<span class="name" title={r.orgName}><bdi>{r.orgName}</bdi></span>
								{#snippet sub()}<span class="id">{r.orgId}</span>{/snippet}
							</CellLead>
						</div>
					</td>
					<RequestCells {r} />
					<td>
						<div class="actions">
							{#if r.status === 'active'}
								<Button size={28} variant="solid" disabled={model.busy} onclick={() => model.open(r)}>{m.support_access_open_org()}</Button>
								<Button size={28} scheme="w" variant="plain" disabled={model.busy} onclick={() => model.end(r)}>{m.support_access_end()}</Button>
							{:else if r.status === 'pending'}
								<Button size={28} scheme="g" variant="plain" disabled={model.busy} onclick={() => model.end(r)}>{m.support_access_withdraw()}</Button>
							{/if}
						</div>
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
</PageBody>

<RequestForm {model} bind:open={asking} onsent={sent} />

<style>
	/* the owners of the organization write this name: it is cut here and never pushes the buttons out of view */
	.org {
		width: 200px;
	}

	.name {
		font-weight: 600;
	}

	/* the id says which organization it is: it breaks at its hyphens and is never cut */
	.id {
		white-space: normal;
	}

	/* the two buttons stand under each other where a long name and reason leave no room beside them */
	.actions {
		display: flex;
		flex-wrap: wrap;
		justify-content: flex-end;
		gap: var(--miso-sp-04);
	}
</style>
