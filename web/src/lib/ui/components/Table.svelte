<script lang="ts">
	import type { Snippet } from 'svelte';

	interface Props {
		/** <th> cells */
		header?: Snippet;
		/** <tr> rows */
		children?: Snippet;
		/** so many columns that their usual values do not fit on one line each: those may wrap at a blank */
		crowded?: boolean;
	}

	let { header, children, crowded = false }: Props = $props();

	// an element with the class wrap holds text from outside: only a long text of it may break, so a long value in one
	// column never breaks the short values of the others. The mark data-long tells the long from the usual
	const LONG = 40;
	function markLong(table: HTMLElement) {
		const mark = () => {
			for (const el of table.querySelectorAll('td, .wrap')) el.toggleAttribute('data-long', (el.textContent ?? '').trim().length > LONG);
		};
		mark();
		const changes = new MutationObserver(mark);
		changes.observe(table, { subtree: true, childList: true, characterData: true });
		return () => changes.disconnect();
	}
</script>

<!-- a box of its own: on a narrow screen a wide table scrolls in it, not the page -->
<div class="miso-table-box">
	<table class={['miso-table', crowded && 'miso-table--crowded']} {@attach markLong}>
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

	/* a long value breaks anywhere and leaves the page its width; below 1024px the box of the table scrolls instead */
	@media (min-width: 1024px) {
		.miso-table :global(.wrap[data-long]) {
			min-width: 90px;
			overflow-wrap: anywhere;
			white-space: normal;
		}

		/* beside it the usual values keep their line: names, logins, times */
		.miso-table:not(.miso-table--crowded):has(:global(.wrap[data-long])) :global(:is(td, .wrap):not([data-long])) {
			white-space: nowrap;
		}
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
