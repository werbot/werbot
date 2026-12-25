<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { page } from '$app/state';
	import { Button, EmptyState, Spinner } from '#lib/ui/index.js';
	import { apps } from '#lib/api.js';
	import { consoleRefusal, consoleRequest, openConsole } from '#lib/apps/console.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let failed = $state(false);
	let refused = $state.raw<ReturnType<typeof consoleRefusal>>(null);

	// an answer that comes after the person left the page must not take them to the cloud
	let left = false;
	onDestroy(() => (left = true));

	// Back from the cloud may restore this page as it was left, spinning for a sign-in that is over
	function restored(e: PageTransitionEvent) {
		if (e.persisted) refused = { text: m.apps_console_again(), retry: true };
	}

	async function open() {
		failed = false;
		refused = null;
		try {
			const { target } = await apps.openConsole(consoleRequest(page.params.id ?? '', page.url.searchParams));
			if (!left) openConsole(target);
		} catch (e) {
			refused = consoleRefusal(e);
			failToast(refused?.text ?? e);
			failed = true;
		}
	}

	onMount(open);
</script>

<svelte:window onpageshow={restored} />

<PageHeader title={m.apps_open_console()} breadcrumbs={[{ label: m.resources_title(), href: '/resources' }, { label: m.apps_open_console() }]} />
<PageBody>
	{#if refused}
		<EmptyState icon="cloud" title={refused.text}>
			{#snippet actions()}
				{#if refused?.retry}<Button scheme="g" variant="plain" size={40} iconLeft="repeat" onclick={open}>{m.common_retry()}</Button>{/if}
			{/snippet}
		</EmptyState>
	{:else if failed}
		<LoadFailed onretry={open} />
	{:else}
		<p class="wait"><Spinner />{m.apps_console_redirecting()}</p>
	{/if}
</PageBody>

<style>
	.wait {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-12);
	}
</style>
