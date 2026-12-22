<script lang="ts">
	import { goto } from '$app/navigation';
	import { Breadcrumbs, Button, Modal, Spinner, toast } from '#lib/ui/index.js';
	import { resources } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
	import ResourceForm, { type ResourceValues } from '#lib/resources/ResourceForm.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { categoryIcon, categoryLabel, groupTypes } from './icons.js';
	import { typeKey, typeTiles } from './presets.js';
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

	let groups = $derived(groupTypes(types ?? []));
	let tiles = $derived(typeTiles(groups.find((g) => g.category === category)?.types ?? []));
	let step = $derived(picked ? 3 : category ? 2 : 1);
	let crumbs = $derived(
		[m.resources_step_category(), categoryLabel(category), tiles.find((t) => t.value === picked)?.label ?? '']
			.slice(0, step)
			.map((label) => ({ label }))
	);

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

<Modal bind:open plain title={m.resources_new()} width={720}>
	<div class={['body', step === 3 && 'body--form', step === 2 && tiles.length > 12 && 'body--long']}>
		{#if types}
			<div class="steps">
				{#if step === 2}<Button scheme="g" variant="plain" iconLeft="arrows/chevron-left" onclick={back}>{m.resources_back()}</Button>{/if}
				<Breadcrumbs items={crumbs} />
			</div>
			{#if step === 1}
				<TileGrid
					label={m.resources_step_category()}
					tiles={groups.map((g) => ({ value: g.category, label: categoryLabel(g.category), icon: categoryIcon(g.category) }))}
					onpick={(v) => (category = v)}
				/>
			{:else if step === 2}
				<TileGrid label={m.resources_step_type()} {tiles} onpick={(v) => (picked = v)} />
			{:else}
				<ResourceForm {types} {picked} onsubmit={create} onback={back} onpoolerror={poolError} />
			{/if}
		{:else if failed}<LoadFailed onretry={loadTypes} />{:else}<Spinner />{/if}
	</div>
</Modal>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		/* 28px, the modal's own side padding: the same on the bottom edge */
		--pad: calc(var(--miso-sp-16) + var(--miso-sp-12));
		padding: var(--miso-sp-12) var(--pad) var(--pad);
	}

	/* step 3: the sticky footer carries the bottom padding */
	.body--form {
		padding-bottom: 0;
	}

	/* step 3 and a long list of types are tall: they may use more of the viewport than the modal's 13vh offset
	   and 74vh cap, so they fit without an inner scroll on a laptop screen; the scroll stays for smaller ones */
	:global(.miso-modal-overlay):has(.body--form, .body--long) {
		padding-block: 5vh;
	}

	:global(.miso-modal):has(.body--form, .body--long) {
		max-height: 90vh;
	}

	.steps {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-12);
	}
</style>
