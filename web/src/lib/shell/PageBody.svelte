<script lang="ts">
	import type { Snippet } from 'svelte';

	interface Props {
		/** max content width in px, on the header's left edge (demo sections: 680, wide ones 960) */
		width?: number;
		/** list page: the table runs to the work-area edges (demo project) */
		flush?: boolean;
		/** takes the height of the work area under the header: for a screen that fills it (the layout styles .work) */
		fill?: boolean;
		children: Snippet;
	}

	let { width, flush = false, fill = false, children }: Props = $props();
</script>

<!-- work-area body under PageHeader -->
<div class={['pb', flush && 'pb--flush', fill && 'pb--fill']} style:--pb-width={width ? `${width}px` : undefined}>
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

	.pb--fill {
		flex: 1 0 auto;
	}

	/* demo project: banners and skeletons keep the toolbar inset (.prj__toolbar 8px 16px) */
	.pb--flush {
		gap: 16px;
		padding: 16px 20px;
	}

	/* a message (a failed load, an empty state) is in the middle of the work area, as on a list page; what stands beside
	   it keeps the width of the page. A page that has cards as well is loaded: its message stays with them */
	.pb:has(> :global(.miso-empty)):not(:has(> :global(.miso-settings-card))) {
		max-width: none;
	}

	/* a drawer or a modal of the page stands here too: it lies over the window and keeps its own width */
	.pb:has(> :global(.miso-empty)):not(:has(> :global(.miso-settings-card))) > :global(:not(.miso-empty, .miso-drawer, .miso-drawer-backdrop, .miso-modal-overlay)) {
		max-width: var(--pb-width, none);
	}

	/* nothing but the message: it has the place of a list page */
	.pb:has(> :global(.miso-empty:only-child)) {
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
