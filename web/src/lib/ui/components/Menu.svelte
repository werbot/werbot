<script lang="ts">
	import type { Snippet } from 'svelte';

	interface Props {
		/** menu min width in px */
		minWidth?: number;
		/** `presentation` for a panel whose list has a role of its own */
		role?: 'menu' | 'presentation';
		children?: Snippet;
	}

	let { minWidth = 200, role = 'menu', children }: Props = $props();
</script>

<div class="miso-menu" style:min-width="{minWidth}px" {role}>
	{@render children?.()}
</div>

<style>
	.miso-menu {
		display: flex;
		flex-direction: column;
		gap: 1px;
		padding: 4px;
		box-sizing: border-box;
		max-width: 320px;
		border-radius: var(--miso-radius-12);
		background: var(--miso-menu-cont);
		box-shadow: var(--miso-shadow-mod-minor);
	}

	.miso-menu :global(.miso-menu-group + .miso-menu-group) {
		margin-top: 4px;
		padding-top: 4px;
		border-top: 1px solid var(--miso-line-tertiary);
	}
</style>
