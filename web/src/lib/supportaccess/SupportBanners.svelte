<script lang="ts">
	import { Banner, Button } from '#lib/ui/index.js';
	import { OwnEnd } from '#lib/supportaccess/end.svelte.js';
	import { m } from '#lib/paraglide/messages.js';

	/** own: the ids of the accesses that are the caller's own, only in a session of support */
	let { list, own }: { list: { id: string; text: string; msp?: boolean }[]; own: string[] } = $props();

	// no window: it only takes away the caller's own access
	const ending = new OwnEnd();
</script>

{#each list as b (b.id)}
	<Banner tone="warning">
		{#if own.includes(b.id)}
			<span class="own">
				<span class="name">{b.text}</span>
				<Button size={28} scheme="w" variant="solid" disabled={ending.busy} onclick={() => ending.end(b.id, b.msp)}>{m.support_access_end()}</Button>
			</span>
		{:else}
			<span class="name">{b.text}</span>
		{/if}
	</Banner>
{/each}

<style>
	/* the text has a name that may be long and without a space */
	.name {
		overflow-wrap: anywhere;
		min-width: 0;
	}

	.own {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-08);
	}
</style>
