<script lang="ts">
	import { page } from '$app/state';
	import { Icon } from '#lib/ui/index.js';
	import { PAGE_SIZE, lastPage, pageHref, pageItems, pageParam } from '#lib/pager.js';
	import { m } from '#lib/paraglide/messages.js';

	// total: rows matching the filter (the server's total); the page lives in ?page=.
	// A list whose server counts no total passes next instead (the next page, 0 after the last): no range, only the pages
	// keepScroll: the list scrolls by itself, or other content shares its page
	let { total, next, size = PAGE_SIZE, keepScroll = false }: { total?: number; next?: number; size?: number; keepScroll?: boolean } = $props();

	const current = $derived(pageParam(page.url));
	const last = $derived(lastPage({ total, next, size }, current));
	const from = $derived((current - 1) * size + 1);
	const to = $derived(Math.min(current * size, total ?? 0));
	const shown = $derived(total === undefined ? last > 1 : total > 0 && from <= total);

	// the work area scrolls, not the window: a new page starts at its top
	let nav = $state<HTMLElement>();
	$effect(() => {
		void current;
		if (!keepScroll) nav?.closest('.miso-scroll')?.scrollTo({ top: 0 });
	});
</script>

{#snippet step(n: number, icon: 'arrows/chevron_lg-left' | 'arrows/chevron_lg-right', label: string)}
	{#if n >= 1 && n <= last}
		<a class="pager__item" href={pageHref(page.url, n)} aria-label={label}><Icon name={icon} size={16} /></a>
	{:else}
		<span class="pager__item pager__item--off" aria-hidden="true"><Icon name={icon} size={16} /></span>
	{/if}
{/snippet}

{#if shown}
	<nav class="pager" aria-label={m.pagination_label()} bind:this={nav}>
		{#if total !== undefined}<span class="pager__range">{m.pagination_range({ from, to, total })}</span>{/if}
		{#if last > 1}
			<div class="pager__pages">
				{@render step(current - 1, 'arrows/chevron_lg-left', m.pagination_prev())}
				{#each pageItems(current, last) as n, i (n || `gap${i}`)}
					{#if n === 0}
						<span class="pager__gap">…</span>
					{:else}
						<a class={['pager__item', n === current && 'pager__item--on']} href={pageHref(page.url, n)} aria-current={n === current ? 'page' : undefined}>{n}</a>
					{/if}
				{/each}
				{@render step(current + 1, 'arrows/chevron_lg-right', m.pagination_next())}
			</div>
		{/if}
	</nav>
{/if}

<style>
	.pager {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		justify-content: space-between;
		gap: var(--miso-sp-12);
	}

	.pager__range {
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
		font-variant-numeric: tabular-nums;
	}

	.pager__pages {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-04);
	}

	.pager__item,
	.pager__gap {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		min-width: 32px;
		height: 32px;
		padding: 0 8px;
		box-sizing: border-box;
		border-radius: var(--miso-radius-08);
		font: var(--miso-font-ui-13-med);
		font-variant-numeric: tabular-nums;
		color: var(--miso-txt-secondary);
		text-decoration: none;
	}

	.pager__item {
		transition: background 0.15s ease;
	}

	a.pager__item:hover {
		background: var(--miso-hlt-g-hover);
		color: var(--miso-txt-primary);
	}

	a.pager__item:focus-visible {
		outline: none;
		box-shadow: 0 0 0 2px var(--miso-cont-top), 0 0 0 4px var(--miso-hlt-g-invert);
	}

	.pager__item--on,
	a.pager__item--on:hover {
		background: var(--miso-hlt-g-invert);
		color: var(--miso-txt-flip);
		font-weight: 700;
	}

	.pager__item--off {
		opacity: 0.35;
	}

	.pager__gap {
		min-width: 20px;
		padding: 0;
		color: var(--miso-txt-tertiary);
	}
</style>
