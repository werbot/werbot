<script lang="ts">
	import type { Snippet } from 'svelte';

	interface Props {
		/** <th> cells */
		header?: Snippet;
		/** <tr> rows */
		children?: Snippet;
	}

	let { header, children }: Props = $props();
</script>

<!-- a box of its own: on a narrow screen a wide table scrolls in it, not the page -->
<div class="miso-table-box">
	<table class="miso-table">
		{#if header}
			<thead>
				<tr>{@render header()}</tr>
			</thead>
		{/if}
		<tbody>
			{@render children?.()}
		</tbody>
	</table>
</div>

<style>
	.miso-table {
		width: 100%;
		border-collapse: collapse;
	}

	@media (max-width: 1023.98px) {
		.miso-table-box {
			overflow-x: auto;
		}
	}

	.miso-table :global(th) {
		padding: 6px 8px;
		font: var(--miso-font-caption-11-upper);
		text-transform: uppercase;
		letter-spacing: 0.05em;
		color: var(--miso-txt-tertiary);
		text-align: left;
		border-bottom: 1px solid var(--miso-line-tertiary);
		white-space: nowrap;
	}

	.miso-table :global(td) {
		height: 40px;
		padding: 4px 8px;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-primary);
		border-bottom: 1px solid var(--miso-line-ghost);
	}

	/* a cell of text from outside that may have no place to break (a login, an address, a reason) breaks anywhere,
	   and the table keeps the width of the page */
	.miso-table :global(td.wrap) {
		min-width: 80px;
		overflow-wrap: anywhere;
		white-space: normal;
	}

	/* the one-line pills of a cell: without a bound their ellipsis never comes */
	.miso-table :global(.miso-badge),
	.miso-table :global(.miso-chip__text),
	.miso-table :global(.miso-inline-edit__value) {
		max-width: 240px;
	}

	.miso-table :global(tbody tr) {
		transition: background 80ms ease;
	}

	.miso-table :global(tbody tr:hover) {
		background: var(--miso-hlt-easy);
	}

	.miso-table :global(tbody tr[aria-selected='true']) {
		background: var(--miso-hlt-selected);
	}
</style>
