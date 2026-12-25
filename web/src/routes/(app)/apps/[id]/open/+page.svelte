<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Spinner } from '#lib/ui/index.js';
	import { apps } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let failed = $state(false);

	// state comes from the application's login redirect: the same call answers with the URL that finishes that login
	async function open() {
		failed = false;
		const { searchParams } = page.url;
		try {
			const { url } = await apps.openApp({ resourceId: page.params.id ?? '', next: searchParams.get('next') ?? '', state: searchParams.get('state') ?? '' });
			location.assign(url);
		} catch (e) {
			failToast(e);
			failed = true;
		}
	}

	onMount(open);
</script>

<PageHeader title={m.apps_open_title()} breadcrumbs={[{ label: m.resources_title(), href: '/resources' }, { label: m.apps_open_title() }]} />
<PageBody>
	{#if failed}
		<LoadFailed onretry={open} />
	{:else}
		<p class="wait"><Spinner />{m.apps_open_redirecting()}</p>
	{/if}
</PageBody>

<style>
	.wait {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-12);
	}
</style>
