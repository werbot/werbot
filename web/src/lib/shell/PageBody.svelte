<script lang="ts">
	import type { Snippet } from 'svelte';

	interface Props {
		/** max content width in px, on the header's left edge (demo sections: 680, wide ones 960) */
		width?: number;
		/** list page: the table runs to the work-area edges (demo project) */
		flush?: boolean;
		children: Snippet;
	}

	let { width, flush = false, children }: Props = $props();
</script>

<!-- work-area body under PageHeader -->
<div class={['pb', flush && 'pb--flush']} style:--pb-width={width ? `${width}px` : undefined}>
	{@render children()}
</div>

<style>
	/* demo administration sections (.sec, .api, .tc): column, gap 24, padding 24; the cards line up with the page title */
	.pb {
		display: flex;
		flex-direction: column;
		gap: 24px;
		margin: 0;
		padding: 24px;
		max-width: var(--pb-width, none);
	}

	/* demo project: banners and skeletons keep the toolbar inset (.prj__toolbar 8px 16px) */
	.pb--flush {
		gap: 16px;
		padding: 16px 20px;
	}

	/* a page with nothing but a message (a failed load, an empty state) has it where a list page does */
	.pb:has(> :global(.miso-empty:only-child)) {
		max-width: none;
		padding: 16px 20px;
	}

	/* the list table bleeds to both work-area edges */
	.pb--flush > :global(.miso-table-box) {
		width: calc(100% + 40px);
		margin: 0 -20px;
	}

	.pb--flush > :global(.miso-table-box:first-child) {
		margin-top: -16px;
	}

	/* .tt__td--name{padding-left:20px}: edge cells keep the demo inset */
	.pb--flush > :global(.miso-table-box) :global(:is(th, td):first-child) {
		padding-left: 20px;
	}

	.pb--flush > :global(.miso-table-box) :global(:is(th, td):last-child) {
		padding-right: 20px;
	}
</style>
