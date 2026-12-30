<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Badge, Button, Drawer, EmptyState, MenuItem, Modal, Skeleton, Table, toast } from '#lib/ui/index.js';
	import { auditSinks } from '#lib/api.js';
	import { failToast, refusal, serverText } from '#lib/errors.js';
	import { fmtShort } from '#lib/format.js';
	import type { AuditSink, AuditSinkKind } from '#lib/gen/werbot/v1/audit_pb.js';
	import FailingBanner from '#lib/auditsinks/FailingBanner.svelte';
	import ResetDialog from '#lib/auditsinks/ResetDialog.svelte';
	import SinkForm from '#lib/auditsinks/SinkForm.svelte';
	import { canDisable, disableInput, failingNames, fromDraft, lagText, locked, toDraft, type SinkDraft } from '#lib/auditsinks/sink.js';
	import CellLead from '#lib/CellLead.svelte';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { selectOpen } from '#lib/selectOpen.js';
	import { m } from '#lib/paraglide/messages.js';

	let list = $state<AuditSink[]>([]);
	let kinds = $state<AuditSinkKind[]>([]);
	let loaded = $state(false);
	let failed = $state(false);
	let menuOpen = $state('');
	let removing = $state<AuditSink | null>(null);
	let disabling = $state<AuditSink | null>(null);
	let resetting = $state<AuditSink | null>(null);
	// the webhook secret Create generated: shown once, then gone
	let secret = $state('');
	// the drawer edits `editing` ('new' for a new sink) through `draft`
	let editing = $state('');
	let draft = $state<SinkDraft>(toDraft());

	const current = $derived(list.find((s) => s.id === editing));
	const readOnly = $derived(!!current && locked(current.kind, kinds, page.data.features));
	const failing = $derived(failingNames(list));

	async function refresh() {
		const [l, k] = await Promise.all([auditSinks.list({}), auditSinks.listSinkKinds({})]);
		[list, kinds] = [l.sinks, k.kinds];
		loaded = true;
	}

	// a failed load toasts and swaps the list for LoadFailed until a reload succeeds
	const load = () => refresh().then(() => (failed = false), (e) => ((failed = true), failToast(e)));

	function edit(s?: AuditSink) {
		draft = toDraft(s);
		editing = s?.id ?? 'new';
	}

	async function save() {
		const input = fromDraft(draft);
		try {
			if (editing === 'new') secret = (await auditSinks.create(input)).secret;
			else await auditSinks.update({ ...input, sink: { ...input.sink, id: editing } });
			editing = '';
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(refusal(serverText(e)));
		}
		await load();
	}

	// a failed delivery is a result: its text goes to the toast
	async function test(s: AuditSink) {
		try {
			const res = await auditSinks.test({ id: s.id });
			if (res.delivered) toast({ tone: 'success', text: m.audit_export_test_ok() });
			else failToast(m.audit_export_test_failed({ error: res.error }));
		} catch (e) {
			failToast(e);
		}
	}

	// an expired license leaves only this Update: the sink as listed, disabled
	async function disable() {
		const s = disabling;
		disabling = null;
		if (!s) return;
		try {
			await auditSinks.update(disableInput(s));
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(refusal(serverText(e)));
		}
		await load();
	}

	async function remove() {
		const s = removing;
		removing = null;
		if (!s) return;
		try {
			await auditSinks.delete({ id: s.id });
			toast({ tone: 'success', text: m.common_deleted() });
		} catch (e) {
			failToast(e);
		}
		await load();
	}

	onMount(load);
</script>

<PageHeader title={m.audit_export_title()}>
	{#snippet toolbar()}
		{#if list.length > 0}
			<Button variant="solid" size={40} iconLeft="plus" onclick={() => edit()}>{m.audit_export_add()}</Button>
		{/if}
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={4} />
	{:else if list.length === 0}
		<EmptyState icon="output" title={m.audit_export_empty()}>
			{#snippet actions()}
				<Button variant="solid" size={40} iconLeft="plus" onclick={() => edit()}>{m.audit_export_add()}</Button>
			{/snippet}
		</EmptyState>
	{:else}
		{#if failing.length}<FailingBanner names={failing} link={false} />{/if}
		<Table>
			{#snippet header()}
				<th>{m.audit_export_name()}</th>
				<th>{m.audit_export_format()}</th>
				<th>{m.audit_export_categories()}</th>
				<th>{m.audit_export_status()}</th>
				<th>{m.audit_export_lag()}</th>
				<th>{m.audit_export_last_error()}</th>
				<th></th>
			{/snippet}
			{#each list as s (s.id)}
				<tr>
					<td>
						<CellLead icon="output">
							<button class="row-name" onclick={() => edit(s)}>{s.name}</button>
							{#snippet sub()}{[s.kind, s.config?.url || s.config?.address].filter(Boolean).join(' · ')}{/snippet}
						</CellLead>
					</td>
					<td class="muted">{s.format}</td>
					<td class="muted">{s.categories.join(', ')}</td>
					<td>
						{#if !s.enabled}<Badge tone="ghost">{m.audit_export_disabled()}</Badge>
						{:else if s.failingSince}<Badge tone="alert">{m.audit_export_failing({ time: fmtShort(s.failingSince) })}</Badge>
						{:else}<Badge tone="accent">{m.audit_export_ok()}</Badge>{/if}
					</td>
					<td class="muted">{lagText(s)}</td>
					<td class="muted error" title={s.lastError}>{s.lastError || '—'}</td>
					<td class="more">
						<RowMenu bind:open={() => menuOpen === s.id, (v) => (menuOpen = v ? s.id : '')}>
							{#snippet items(close)}
								<MenuItem icon="edit" onclick={() => (close(), edit(s))}>{m.common_edit()}</MenuItem>
								<MenuItem icon="send" onclick={() => (close(), test(s))}>{m.audit_export_test()}</MenuItem>
								{#if canDisable(s, kinds, page.data.features)}
									<MenuItem icon="pause" onclick={() => (close(), (disabling = s))}>{m.audit_export_disable()}</MenuItem>
								{/if}
								<!-- a locked sink refuses a cursor move -->
								{#if !locked(s.kind, kinds, page.data.features)}
									<MenuItem icon="refresh" onclick={() => (close(), (resetting = s))}>{m.audit_export_reset()}</MenuItem>
								{/if}
								<MenuItem icon="trash" danger onclick={() => (close(), (removing = s))}>{m.audit_export_delete()}</MenuItem>
							{/snippet}
						</RowMenu>
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
</PageBody>

<!-- Escape reaches the drawer too: ignore it while a select popup or a menu is open -->
<Drawer
	bind:open={() => editing !== '', (v) => !v && !selectOpen() && !menuOpen && (editing = '')}
	resizable
	snapPoints={[560, 720]}
	width={560}
	title={current?.name ?? m.audit_export_add()}
>
	{#if editing}
		<SinkForm id="sink" bind:draft {kinds} sinkId={current?.id ?? ''} hasSecret={!!current?.hasSecret} locked={readOnly} onsubmit={save} />
	{/if}
	{#snippet footer()}
		<span class="grow"></span>
		<Button size={40} scheme="g" variant="plain" onclick={() => (editing = '')}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="sink" variant="solid" disabled={readOnly}>{current ? m.settings_save() : m.audit_export_create()}</Button>
	{/snippet}
</Drawer>

<ResetDialog sink={resetting} onclose={() => (resetting = null)} ondone={load} />

<Modal open={secret !== ''} onclose={() => (secret = '')} title={m.audit_export_secret_title()} width={560}>
	<div class="shown">
		<p>{m.audit_export_secret_once()}</p>
		<CopyKey value={secret} label={m.audit_export_copy()} failed={m.audit_export_copy_failed()} />
	</div>
</Modal>

<Modal open={disabling !== null} onclose={() => (disabling = null)} title={m.audit_export_disable()}>
	<p>{m.audit_export_disable_confirm()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (disabling = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={disable}>{m.audit_export_disable()}</Button>
	{/snippet}
</Modal>

<Modal open={removing !== null} onclose={() => (removing = null)} title={m.audit_export_delete()}>
	<p>{m.audit_export_delete_confirm()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (removing = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{m.audit_export_delete()}</Button>
	{/snippet}
</Modal>

<style>
	.shown {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-16);
	}

	.shown p {
		margin: 0;
	}

	.more {
		text-align: right;
	}

	.muted {
		color: var(--miso-txt-secondary);
	}

	.error {
		max-width: 200px;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.grow {
		flex: 1;
	}
</style>
