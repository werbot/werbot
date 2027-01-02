<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { Button, EmptyState } from '#lib/ui/index.js';
	import { m } from '#lib/paraglide/messages.js';
	import PublicLayout from './(public)/+layout.svelte';

	// an unknown address, or a page that failed to load: its error text is not for the visitor
	let missing = $derived(page.status === 404);
</script>

<PublicLayout home="/">
	<EmptyState icon={missing ? 'question' : 'warning'}>
		<h1>{missing ? m.error_page_not_found() : m.error_unknown()}</h1>
		{#if missing}<p>{m.error_page_not_found_text()}</p>{/if}
		{#snippet actions()}
			<Button variant="solid" size={40} onclick={() => goto('/')}>{m.error_page_home()}</Button>
		{/snippet}
	</EmptyState>
</PublicLayout>

<style>
	p {
		margin: var(--miso-sp-08) 0 0;
	}
</style>
