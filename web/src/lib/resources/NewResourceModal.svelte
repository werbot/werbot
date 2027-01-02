<script lang="ts">
	import { goto } from '$app/navigation';
	import { Button, Modal, Spinner, toast } from '#lib/ui/index.js';
	import { resources } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
	import ResourceForm, { type ResourceValues } from '#lib/resources/ResourceForm.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import '#lib/supportaccess/tall-window.css';
	import { categoryIcon, categoryLabel, groupTypes } from './icons.js';
	import { tileGroups } from './presets.js';
	import TileGrid from './TileGrid.svelte';

	let { open = $bindable(false) }: { open?: boolean } = $props();

	let types = $state<ResourceType[]>();
	let failed = $state(false);
	// step 3 remounts the form on every Back/forward: its pool-load error toasts once per open
	let poolWarned = false;
	const poolError = (e: unknown) => {
		if (!poolWarned) failToast(e);
		poolWarned = true;
	};
	let category = $state('');
	/** typeKey of the picked tile */
	let picked = $state('');
	// the form of step 3 can be saved
	let ready = $state(false);

	let groups = $derived(groupTypes(types ?? []));
	/** the headed groups of tiles of step 1 or 2: both start at one height, so the first tile stays in place */
	let blocks = $derived(
		category
			? tileGroups(groups.find((g) => g.category === category)?.types ?? [])
			: [{ label: m.resources_group_categories(), tiles: groups.map((g) => ({ value: g.category, label: categoryLabel(g.category), icon: categoryIcon(g.category) })) }]
	);
	let tiles = $derived(blocks.flatMap((g) => g.tiles));
	let step = $derived(picked ? 3 : category ? 2 : 1);
	// where the wizard is; empty on the first step
	let path = $derived([category && categoryLabel(category), tiles.find((t) => t.value === picked)?.label].filter(Boolean).join(' / '));

	function pick(value: string) {
		if (category) picked = value;
		else category = value;
	}

	function back() {
		if (picked) picked = '';
		else category = '';
	}

	async function create(v: ResourceValues) {
		try {
			const { resource } = await resources.createResource(v);
			toast({ tone: 'success', text: m.common_saved() });
			open = false;
			await goto('/resources/' + resource?.id);
		} catch (e) {
			failToast(e);
		}
	}

	function loadTypes() {
		failed = false;
		resources.listResourceTypes({}).then(
			(r) => (types = r.types),
			(e) => ((failed = true), failToast(e))
		);
	}

	// types load on the first open
	$effect(() => {
		if (!open) {
			category = picked = '';
			poolWarned = false;
			return;
		}
		if (!types) loadTypes();
	});
</script>

<Modal bind:open plain title={m.resources_new()} subtitle={path} width={720} footer={step > 1 ? footer : undefined}>
	<!-- tall on every step, so that it stays in place between them; the scroll stays for screens smaller than a laptop's -->
	<div class={['body', 'tall-window', step > 1 && 'body--footed']}>
		{#if types}
			{#if step < 3}
				{#each blocks as group (group.label)}
					<div class="group">
						<h3>{group.label}</h3>
						<!-- the density goes by all tiles of the step -->
						<TileGrid label={group.label} tiles={group.tiles} dense={tiles.length > 12} onpick={pick} />
					</div>
				{/each}
			{:else}
				<ResourceForm {types} {picked} formId="new-resource" bind:ready onsubmit={create} onpoolerror={poolError} />
			{/if}
		{:else if failed}<LoadFailed onretry={loadTypes} />{:else}<Spinner />{/if}
	</div>
</Modal>

{#snippet footer()}
	<!-- a Back of its own on each step: the focus that was on it goes on to the new step -->
	{#key step}<Button size={40} scheme="g" variant="plain" onclick={back}>{m.resources_back()}</Button>{/key}
	{#if step === 3}<Button size={40} type="submit" form="new-resource" variant="solid" disabled={!ready}>{m.resources_save()}</Button>{/if}
{/snippet}

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		/* 28px, the modal's own side padding: the same on the bottom edge */
		--pad: calc(var(--miso-sp-16) + var(--miso-sp-12));
		padding: var(--miso-sp-12) var(--pad) var(--pad);
	}

	/* the footer closes the window: less room above it */
	.body--footed {
		padding-bottom: var(--miso-sp-16);
	}

	.group {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	h3 {
		margin: 0;
		font: var(--miso-font-ui-11-med);
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--miso-txt-tertiary);
	}
</style>
