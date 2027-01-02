<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { Button, Drawer, EmptyState, MenuItem, Modal, Skeleton, Table, toast, type SelectOption } from '#lib/ui/index.js';
	import { gateways, secretStores } from '#lib/api.js';
	import { failToast, orgStateText, serverText } from '#lib/errors.js';
	import type { SecretStore, SecretStoreKind } from '#lib/gen/werbot/v1/secret_store_pb.js';
	import CellLead from '#lib/CellLead.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { selectOpen } from '#lib/selectOpen.js';
	import SecretStoreForm from '#lib/secretstores/SecretStoreForm.svelte';
	import WorkloadIdentityPanel from '#lib/secretstores/WorkloadIdentityPanel.svelte';
	import { fromDraft, locked, toDraft, type StoreDraft } from '#lib/secretstores/fields.js';
	import { m } from '#lib/paraglide/messages.js';

	let list = $state<SecretStore[]>([]);
	let pools = $state<SelectOption[]>([]);
	let kinds = $state<SecretStoreKind[]>([]);
	let loaded = $state(false);
	let failed = $state(false);
	let menuOpen = $state('');
	let removing = $state<SecretStore | null>(null);
	// the drawer edits `editing` ('new' for a new store) through `draft`
	let editing = $state('');
	let draft = $state<StoreDraft>(toDraft());

	const current = $derived(list.find((s) => s.id === editing));
	const readOnly = $derived(!!current && locked(current.kind, kinds, page.data.features));
	const poolNames = (s: SecretStore) => s.poolIds.map((id) => pools.find((p) => p.value === id)?.label ?? id).join(', ');

	async function refresh() {
		const [r, g, k] = await Promise.all([secretStores.listSecretStores({}), gateways.listGateways({}), secretStores.listSecretStoreKinds({})]);
		list = r.stores;
		kinds = k.kinds;
		pools = g.gateways.map((p) => ({ value: p.id, label: p.name }));
		loaded = true;
	}

	// a failed load toasts and swaps the list for LoadFailed until a reload succeeds
	const load = () => refresh().then(() => (failed = false), (e) => ((failed = true), failToast(e)));

	function edit(s?: SecretStore) {
		draft = toDraft(s);
		editing = s?.id ?? 'new';
	}

	// the typed secret never outlives the form
	function closeDrawer() {
		editing = '';
		draft = toDraft();
	}

	async function save() {
		const input = fromDraft(draft, kinds);
		try {
			if (editing === 'new') await secretStores.createSecretStore({ ...input, name: draft.name.trim(), kind: draft.kind });
			else await secretStores.updateSecretStore({ ...input, id: editing });
			closeDrawer();
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(serverText(e));
		}
		await load();
	}

	async function remove() {
		const s = removing;
		removing = null;
		if (!s) return;
		try {
			await secretStores.deleteSecretStore({ id: s.id });
			toast({ tone: 'success', text: m.common_deleted() });
		} catch (e) {
			failToast(orgStateText(e) || (ConnectError.from(e).code === Code.FailedPrecondition ? m.secretstores_delete_in_use() : e));
		}
		await load();
	}

	onMount(load);
</script>

<PageHeader title={m.secretstores_title()}>
	{#snippet toolbar()}
		{#if list.length > 0}
			<Button variant="solid" size={40} iconLeft="plus" onclick={() => edit()}>{m.secretstores_create()}</Button>
		{/if}
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={4} />
	{:else if list.length === 0}
		<EmptyState icon="lock-fill" title={m.secretstores_empty()}>
			{#snippet actions()}
				<Button variant="solid" size={40} iconLeft="plus" onclick={() => edit()}>{m.secretstores_create()}</Button>
			{/snippet}
		</EmptyState>
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.secretstores_name()}</th>
				<th>{m.secretstores_address()}</th>
				<th>{m.secretstores_auth_method()}</th>
				<th>{m.secretstores_pools()}</th>
				<th></th>
			{/snippet}
			{#each list as s (s.id)}
				<tr>
					<td>
						<CellLead icon="lock_sm">
							<button class="row-name" onclick={() => edit(s)}>{s.name}</button>
							{#snippet sub()}{s.kind}{s.namespace ? ` · ${s.namespace}` : ''}{/snippet}
						</CellLead>
					</td>
					<td class="muted wrap">{s.address}</td>
					<td class="muted">{s.authMethod}</td>
					<td class="muted wrap">{poolNames(s)}</td>
					<td class="more">
						<RowMenu bind:open={() => menuOpen === s.id, (v) => (menuOpen = v ? s.id : '')}>
							{#snippet items(close)}
								<MenuItem icon="edit" onclick={() => (close(), edit(s))}>{m.common_edit()}</MenuItem>
								<MenuItem icon="trash" danger onclick={() => (close(), (removing = s))}>{m.secretstores_delete()}</MenuItem>
							{/snippet}
						</RowMenu>
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
	{#if loaded && !failed}<WorkloadIdentityPanel />{/if}
</PageBody>

<!-- Escape reaches the drawer too: ignore it while a select popup or a menu is open -->
<Drawer
	bind:open={() => editing !== '', (v) => !v && !selectOpen() && !menuOpen && closeDrawer()}
	resizable
	snapPoints={[560, 720]}
	width={560}
	title={current?.name ?? m.secretstores_create()}
>
	{#if editing}
		<SecretStoreForm id="store" bind:draft existing={current} {pools} {kinds} locked={readOnly} onsubmit={save} />
	{/if}
	{#snippet footer()}
		<span class="grow"></span>
		<Button size={40} scheme="g" variant="plain" onclick={closeDrawer}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="store" variant="solid" disabled={readOnly}>{current ? m.settings_save() : m.secretstores_create()}</Button>
	{/snippet}
</Drawer>

<Modal open={removing !== null} onclose={() => (removing = null)} title={m.secretstores_delete()}>
	<p>{m.secretstores_delete_confirm()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (removing = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{m.secretstores_delete()}</Button>
	{/snippet}
</Modal>

<style>
	.more {
		text-align: right;
	}

	.muted {
		color: var(--miso-txt-secondary);
	}

	.grow {
		flex: 1;
	}
</style>
