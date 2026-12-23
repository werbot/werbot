<script lang="ts">
	import { onMount } from 'svelte';
	import { invalidate } from '$app/navigation';
	import { page } from '$app/state';
	import { Banner, Button, Modal, PropertyRow, SettingsCard, Skeleton } from '#lib/ui/index.js';
	import { fmtShort } from '#lib/format.js';
	import { Role } from '#lib/gen/werbot/v1/user_pb.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import DeleteDialog from '#lib/orgdata/DeleteDialog.svelte';
	import DeleteSection from '#lib/orgdata/DeleteSection.svelte';
	import { ExportList } from '#lib/orgdata/exportList.svelte.js';
	import ExportSection from '#lib/orgdata/ExportSection.svelte';
	import { exportLink } from '#lib/orgdata/exports.js';
	import FrozenNote from '#lib/orgdata/FrozenNote.svelte';
	import { needsSecret, recordingsNote, unreadableWarning } from '#lib/orgdata/storage.js';
	import StorageForm from '#lib/orgdata/StorageForm.svelte';
	import { StoragePage } from '#lib/orgdata/storagePage.svelte.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	const model = new StoragePage();
	const exports = new ExportList();

	let deleting = $state(false);
	// only an active organization can be deleted by its owner
	const deletable = $derived(page.data.session.role === Role.OWNER && page.data.session.organizationState === 'active');
	const rotation = $derived(!!page.data.features.features?.includes('rotation'));

	const changeable = $derived(model.loaded && !model.failed && model.owner);
	const where = $derived(
		!model.saved
			? m.orgdata_to_installation()
			: model.allowed
				? m.orgdata_to_own({ bucket: model.saved.bucket + (model.saved.prefix && `/${model.saved.prefix}`), endpoint: model.saved.endpoint })
				: m.orgdata_to_installation_by_plan()
	);

	// the limit comes from the layout's GetFeatures: as fresh as the settings
	onMount(() => (void invalidate('app:features'), void model.load()));
</script>

<PageHeader title={m.orgdata_title()}>
	{#snippet toolbar()}
		<div class="actions">
			{#if deletable}
				<Button size={40} scheme="g" variant="plain" iconLeft="block" onclick={() => (deleting = true)}>{m.orgdata_delete()}</Button>
			{/if}
			{#if changeable && model.saved}
				<Button size={40} scheme="g" variant="plain" iconLeft="trash" disabled={model.busy} onclick={model.askRemove}>{m.orgdata_remove()}</Button>
			{/if}
			{#if model.owner && exports.loaded && !exports.failed}
				<Button size={40} variant="fill" iconLeft="archive" disabled={exports.busy || !!exports.closed} aria-busy={exports.busy} title={exports.closed || undefined} onclick={exports.askStart}>{m.orgdata_export_start()}</Button>
			{/if}
			{#if changeable && model.allowed}
				<Button size={40} type="submit" form="org-storage" variant="solid" disabled={model.busy}>{m.orgdata_save()}</Button>
			{/if}
		</div>
	{/snippet}
</PageHeader>
<PageBody width={720}>
	{#if model.failed}
		<LoadFailed onretry={model.load} />
	{:else if !model.loaded}
		<Skeleton variant="text" lines={6} />
	{:else}
		<SettingsCard icon="cloud" title={m.orgdata_storage_title()}>
			<div class="stack">
				<p>{where}</p>
				{#if model.left > 0n}<p class="hint">{recordingsNote(model.saved, model.left)}</p>{/if}
				{#if !model.allowed}<Banner tone="warning">{m.orgdata_not_in_plan()}</Banner>{/if}
				{#if !model.owner}<Banner tone="info">{m.orgdata_owner_only()}</Banner>{/if}
				{#if model.owner && model.allowed}
					<StorageForm
						id="org-storage"
						bind:draft={model.draft}
						secretRequired={needsSecret(model.saved, model.draft)}
						busy={model.busy}
						errors={model.errors}
						onsubmit={model.submit}
						oninput={model.edited}
					/>
				{:else if model.saved}
					<div>
						<PropertyRow label={m.orgdata_endpoint()}>{model.saved.endpoint}</PropertyRow>
						<PropertyRow label={m.orgdata_bucket()}>{model.saved.bucket}</PropertyRow>
						<PropertyRow label={m.orgdata_prefix()}>{model.saved.prefix || '—'}</PropertyRow>
						<PropertyRow label={m.orgdata_region()}>{model.saved.region}</PropertyRow>
						<PropertyRow label={m.orgdata_access_key()}>{model.saved.accessKey}</PropertyRow>
					</div>
				{/if}
				{#if model.saved}<p class="hint">{m.orgdata_verified()}: {fmtShort(model.saved.verifiedAt)}</p>{/if}
			</div>
		</SettingsCard>
	{/if}
	{#if model.owner}<ExportSection model={exports} />{/if}
	{#if deletable}<DeleteSection {rotation} />{/if}
</PageBody>

{#if deleting}
	<DeleteDialog bind:open={deleting} name={page.data.session.organization?.name ?? ''} {rotation} />
{/if}

<Modal open={model.asking === 'change'} onclose={() => (model.asking = '')} title={m.orgdata_change_title()}>
	<p>{m.orgdata_change_confirm()}</p>
	<p>{unreadableWarning(model.left)}</p>
	{#if exports.list.some(exportLink)}<p>{m.orgdata_export_bucket_warning()}</p>{/if}
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (model.asking = '')}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={model.save}>{m.orgdata_save()}</Button>
	{/snippet}
</Modal>

<Modal open={model.asking === 'remove'} onclose={() => (model.asking = '')} title={m.orgdata_remove()}>
	<p>{m.orgdata_remove_confirm()}</p>
	{#if model.left > 0n}<p>{unreadableWarning(model.left)}</p>{/if}
	{#if exports.list.some(exportLink)}<p>{m.orgdata_export_bucket_warning()}</p>{/if}
	<FrozenNote />
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (model.asking = '')}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={model.remove}>{m.orgdata_remove()}</Button>
	{/snippet}
</Modal>

<style>
	/* on a narrow screen the buttons stand below each other */
	.actions {
		display: flex;
		flex-wrap: wrap;
		justify-content: flex-end;
		gap: var(--miso-sp-12);
	}

	.stack {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		/* an address or a prefix may be 256 characters without a space */
		overflow-wrap: anywhere;
	}

	/* the card only: a dialog keeps the margins between its paragraphs */
	.stack p {
		margin: 0;
	}

	.hint {
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
