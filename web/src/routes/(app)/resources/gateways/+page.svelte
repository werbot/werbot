<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { Badge, Button, Drawer, EmptyState, Label, Modal, Skeleton, Table, toast } from '#lib/ui/index.js';
	import { gateways } from '#lib/api.js';
	import { keepLast } from '#lib/keepLast.svelte.js';
	import { failToast, orgStateText } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { Gateway, GatewayInstance } from '#lib/gen/werbot/v1/gateway_pb.js';
	import RowMenu from '#lib/RowMenu.svelte';
	import Ago from '#lib/Ago.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import OnlineBar from '#lib/gateways/OnlineBar.svelte';
	import { connectorTypes } from '#lib/gateways/connectors.js';
	import { typeLabel } from '#lib/resources/icons.js';
	import PoolDetails from '#lib/gateways/PoolDetails.svelte';
	import VersionNotice from '#lib/gateways/VersionNotice.svelte';
	import { removalText } from '#lib/gateways/removal.js';
	import { outdated } from '#lib/gateways/versions.js';
	import FrozenNote from '#lib/orgdata/FrozenNote.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let list = $state<Gateway[]>([]);
	let loaded = $state(false);
	let menuOpen = $state('');
	let instanceMenu = $state('');
	let failed = $state(false);
	let open = $state('');
	interface Confirm {
		title: string;
		text: () => string;
		run: () => Promise<unknown>;
		/** the success toast, Deleted when absent */
		done?: string;
		precondition?: string;
		/** a frozen plan adds back nothing of what run takes away */
		removes?: boolean;
	}
	let confirm = $state<Confirm>();
	let confirming = $state(false);
	let busy = $state(false);
	let tokenOpen = $state(false);

	// polled: a failure toasts once, not on every tick, and swaps the list for LoadFailed until a poll succeeds; a manual Retry always toasts
	async function refresh(manual = false) {
		try {
			({ gateways: list } = await gateways.listGateways({}));
			failed = false;
			loaded = true;
		} catch (e) {
			if (!failed || manual) failToast(e);
			failed = true;
		}
	}

	function ask(question: Confirm) {
		confirm = question;
		confirming = true;
	}

	async function runConfirmed() {
		busy = true;
		try {
			await confirm?.run();
			toast({ tone: 'success', text: confirm?.done ?? m.common_deleted() });
			await refresh();
		} catch (e) {
			failToast(orgStateText(e) || (confirm?.precondition && ConnectError.from(e).code === Code.FailedPrecondition ? confirm.precondition : e));
		}
		busy = false;
		confirming = false;
	}

	const current = $derived(list.find((p) => p.id === open));
	const old = $derived(outdated(list));

	const shown = keepLast(() => current);

	// the open pool vanished from a refetch (deleted elsewhere): close its drawer
	$effect(() => {
		if (loaded && open && !current) {
			open = '';
			tokenOpen = false;
		}
	});

	// the answer of a removal: the sessions of the instances have ended, or did not say so
	async function removed(call: Promise<{ sessionsUnconfirmed: number }>) {
		const { sessionsUnconfirmed: count } = await call;
		if (count > 0) toast({ tone: 'warning', text: m.gateways_delete_unconfirmed({ count }) });
	}

	function askDeletePool(pool: Gateway) {
		ask({
			title: m.gateways_delete(),
			text: () => removalText(m.gateways_delete_confirm(), list.find((p) => p.id === pool.id)?.instances ?? []),
			run: () => removed(gateways.deleteGateway({ id: pool.id })),
			precondition: m.gateways_delete_has_resources()
		});
		refresh(); // the number of sessions as it is now
	}

	function askDeleteInstance(instance: GatewayInstance) {
		ask({
			title: m.gateways_instance_delete(),
			text: () => removalText(m.gateways_instance_delete_confirm(), list.flatMap((p) => p.instances).filter((i) => i.id === instance.id)),
			run: () => removed(gateways.deleteGatewayInstance({ id: instance.id })),
			removes: true
		});
		refresh();
	}

	onMount(() => {
		refresh();
		const timer = setInterval(() => refresh(), 10_000);
		return () => clearInterval(timer);
	});
</script>

{#snippet moreMenu(pool: Gateway, slot: string)}
	<RowMenu label={m.gateways_delete()} onselect={() => askDeletePool(pool)} onedit={slot === 'row' ? () => (open = pool.id) : undefined} bind:open={() => menuOpen === slot + pool.id, (v) => (menuOpen = v ? slot + pool.id : '')} />
{/snippet}

<PageHeader title={m.gateways_title()} count={loaded ? list.length : undefined}>
	{#snippet toolbar()}
		{#if list.length > 0}
			<Button variant="solid" size={40} iconLeft="plus" onclick={() => goto('/resources/gateways/new')}>{m.gateways_new_title()}</Button>
		{/if}
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={() => refresh(true)} />
	{:else if !loaded}
		<Skeleton variant="text" lines={6} />
	{:else if list.length === 0}
		<EmptyState icon="hub" title={m.gateways_empty()}>
			{#snippet actions()}
				<Button variant="solid" size={40} iconLeft="plus" onclick={() => goto('/resources/gateways/new')}>{m.gateways_new_title()}</Button>
			{/snippet}
		</EmptyState>
	{:else}
		{#if old.length}<VersionNotice list={old} />{/if}
		<Table>
			{#snippet header()}
				<th>{m.gateways_col_name()}</th>
				<th>{m.gateways_col_status()}</th>
				<th>{m.gateways_instances_title()}</th>
				<th>{m.gateways_col_created()}</th>
				<th></th>
			{/snippet}
			{#each list as pool (pool.id)}
				<tr>
					<td>
						<CellLead icon="hub">
							<button class="row-name" onclick={() => (open = pool.id)}>{pool.name}</button>
							{#snippet sub()}
								{#each connectorTypes(pool.connectors) as c (c)}<Label variant="soft" size={16}>{typeLabel(c)}</Label>{:else}—{/each}
							{/snippet}
						</CellLead>
					</td>
					<td>
						<Badge tone={pool.online ? 'accent' : 'ghost'}>{pool.online ? m.gateways_online() : m.gateways_offline()}</Badge>
						{#if pool.degraded}<Badge tone="alert">{m.gateways_degraded()}</Badge>{/if}
					</td>
					<td class="muted"><OnlineBar instances={pool.instances} /></td>
					<td class="muted"><Ago ts={pool.createdAt} /></td>
					<td class="more">{@render moreMenu(pool, 'row')}</td>
				</tr>
			{/each}
		</Table>
	{/if}
</PageBody>

<!-- Escape reaches the drawer too: ignore it while the confirm, the token dialog or a menu is open -->
<Drawer bind:open={() => !!current, (v) => !v && !confirming && !tokenOpen && !menuOpen && !instanceMenu && (open = '')} resizable snapPoints={[480, 720]} width={720} title={shown.value?.name}>
	{#if shown.value}
		{@const current = shown.value}
		<div class="actions">{@render moreMenu(current, 'drawer')}</div>
		<PoolDetails
			pool={current}
			reload={refresh}
			bind:creating={tokenOpen}
			bind:instanceMenu
			ondeleteCert={() =>
				ask({ title: m.gateways_apps_delete(), text: m.gateways_apps_delete_confirm, run: () => gateways.deleteAppsCert({ gatewayId: current.id }), removes: true })}
			ondeleteInstance={askDeleteInstance}
			askRevoke={(run) =>
				ask({ title: m.gateways_token_revoke(), text: m.gateways_token_revoke_confirm, run, done: m.gateways_token_revoked(), removes: true })}
		/>
	{/if}
</Drawer>

<Modal bind:open={confirming} title={confirm?.title}>
	{confirm?.text()}
	{#if confirm?.removes}<FrozenNote />{/if}
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (confirming = false)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" disabled={busy} aria-busy={busy} onclick={runConfirmed}>{confirm?.title}</Button>
	{/snippet}
</Modal>

<style>
	.muted {
		color: var(--miso-txt-secondary);
	}

	.more,
	.actions {
		text-align: right;
	}
</style>
