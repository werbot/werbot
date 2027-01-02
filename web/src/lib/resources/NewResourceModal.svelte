<script lang="ts">
	import { goto } from '$app/navigation';
	import { Breadcrumbs, Button, Modal, Spinner, toast } from '#lib/ui/index.js';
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

	let groups = $derived(groupTypes(types ?? []));
	/** the headed groups of tiles of step 1 or 2: both start at one height, so the first tile stays in place */
	let blocks = $derived(
		category
			? tileGroups(groups.find((g) => g.category === category)?.types ?? [])
			: [{ label: m.resources_group_categories(), tiles: groups.map((g) => ({ value: g.category, label: categoryLabel(g.category), icon: categoryIcon(g.category) })) }]
	);
	let tiles = $derived(blocks.flatMap((g) => g.tiles));
	let step = $derived(picked ? 3 : category ? 2 : 1);
	let crumbs = $derived(
		[m.resources_step_category(), categoryLabel(category), tiles.find((t) => t.value === picked)?.label ?? '']
			.slice(0, step)
			.map((label) => ({ label }))
	);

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

<Modal bind:open plain title={m.resources_new()} width={720}>
	<!-- tall on every step, so that it stays in place between them; the scroll stays for screens smaller than a laptop's -->
	<div class={['body', 'tall-window', step === 3 && 'body--form']}>
		{#if types}
			<div class="steps">
				{#if step === 2}<Button scheme="g" variant="plain" iconLeft="arrows/chevron-left" onclick={back}>{m.resources_back()}</Button>{/if}
				<!-- on the first step the heading says it -->
				{#if step > 1}<Breadcrumbs items={crumbs} />{/if}
			</div>
			{#if step < 3}
				{#each blocks as group (group.label)}
					<div class="group">
						<h3>{group.label}</h3>
						<!-- the density goes by all tiles of the step -->
						<TileGrid label={group.label} tiles={group.tiles} dense={tiles.length > 12} onpick={pick} />
					</div>
				{/each}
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

	.steps {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-12);
		/* the height of Back: the row is as high without it */
		min-height: 32px;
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
