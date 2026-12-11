<script lang="ts">
	import { onMount } from 'svelte';
	import { Skeleton } from '#lib/ui/index.js';
	import { cas } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { listKeyStores, type KeyStoreOption } from '#lib/ext/keystores.js';
	import type { OrgCA } from '#lib/gen/werbot/v1/ca_pb.js';
	import CaCard from '#lib/hosts/CaCard.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	// user, target, host, then the OAuth key for owners of the first organization; ListCAs creates them on first use
	let list = $state<OrgCA[]>([]);
	let stores = $state<KeyStoreOption[]>([]);
	let loaded = $state(false);
	let failed = $state(false);

	async function load() {
		try {
			[{ cas: list }, stores] = await Promise.all([cas.listCAs({}), listKeyStores()]);
			failed = false;
			loaded = true;
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	onMount(load);
</script>

<PageHeader title={m.ca_title()} />
<PageBody width={680}>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={6} />
	{:else}
		<div class="cards">
			{#each list as _, i (list[i].purpose)}
				<CaCard bind:ca={list[i]} {stores} />
			{/each}
		</div>
	{/if}
</PageBody>

<style>
	.cards {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-16);
	}
</style>
