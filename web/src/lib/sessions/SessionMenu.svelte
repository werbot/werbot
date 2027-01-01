<script lang="ts">
	import RowMenu from '#lib/RowMenu.svelte';
	import { MenuItem } from '#lib/ui/index.js';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		id: string;
		/** an open terminal that can be watched */
		live: boolean;
		open?: boolean;
		onterminate: () => void;
	}

	let { id, live, open = $bindable(false), onterminate }: Props = $props();
</script>

<RowMenu bind:open>
	{#snippet items(close)}
		{#if live}<MenuItem icon="eye" href={`/activity/sessions/${id}/live`}>{m.sessions_watch()}</MenuItem>{/if}
		<MenuItem icon="close" danger onclick={() => (close(), onterminate())}>{m.live_terminate()}</MenuItem>
	{/snippet}
</RowMenu>
