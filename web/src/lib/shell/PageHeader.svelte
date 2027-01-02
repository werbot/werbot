<script lang="ts">
	import type { Snippet } from 'svelte';
	import type { Attachment } from 'svelte/attachments';
	import { page } from '$app/state';
	import { Breadcrumbs } from '#lib/ui/index.js';
	import type { Crumb } from '#lib/ui/index.js';
	import { roleName } from '#lib/features.js';
	import { roleRedirect } from './nav.js';

	interface Props {
		title: string;
		count?: number;
		breadcrumbs?: Crumb[];
		tabs?: Snippet;
		toolbar?: Snippet;
	}

	let { title, count, breadcrumbs, tabs, toolbar }: Props = $props();

	// a crumb to a page that would lead the role away is text, not a link
	const crumbs = $derived(breadcrumbs?.map((c) => (c.href && roleRedirect(c.href, roleName(page.data.session.role)) ? { label: c.label } : c)));

	// a page opened by its URL or by "back" shows its tab, also where the row is wider than the screen
	const showActive: Attachment<HTMLElement> = (el) => {
		void page.url.pathname;
		el.querySelector('[data-active="true"]')?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
	};
</script>

<!-- work-area header (.headerConfig): crumbs, title + counter, toolbar, tabs -->
<header class="ph">
	{#if crumbs?.length}
		<div class="ph__crumbs"><Breadcrumbs items={crumbs} /></div>
	{/if}
	<div class={['ph__name', crumbs?.length && 'ph__name--crumbs']}>
		<h1 class="ph__title">{title}</h1>
		{#if count !== undefined}
			<span class="ph__count">{count}</span>
		{/if}
		{#if toolbar}
			<div class="ph__toolbar">{@render toolbar()}</div>
		{/if}
	</div>
	{#if tabs}
		<nav class="ph__tabs" {@attach showActive}>{@render tabs()}</nav>
	{:else}
		<div class="ph__tabs"></div>
	{/if}
</header>

<style>
	/* .headerConfig{border-bottom:1px line-secondary}: full width, stays put while the body scrolls */
	.ph {
		position: sticky;
		top: 0;
		z-index: 2;
		background: var(--miso-cont-top);
		border-bottom: 1px solid var(--miso-line-secondary);
	}

	.ph__crumbs {
		padding: 12px 20px 0 26px;
	}

	/* .headerConfig__title-name{padding:2px 20px 8px 22px}, top offset aligns with the column title */
	.ph__name {
		display: flex;
		align-items: center;
		gap: 8px;
		padding: 34px 20px 8px 22px;
		/* as tall as a 40px toolbar button with or without one: pages under one set of tabs keep the header still */
		box-sizing: content-box;
		min-height: 40px;
	}

	/* under the crumbs the title still stands on the line of the column title */
	.ph__name--crumbs {
		padding-top: 2px;
	}

	/* .headerConfig__title-name>.in{font:ui-22-title-1-bold;padding:0 4px} */
	.ph__title {
		margin: 0;
		padding: 0 4px;
		font: var(--miso-font-ui-22-bold);
		color: var(--miso-txt-primary);
		overflow: hidden;
		white-space: nowrap;
		text-overflow: ellipsis;
	}

	.ph__count {
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	/* toolbar sits on the right: primary action last */
	.ph__toolbar {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-12);
		margin-left: auto;
	}

	/* every control of a toolbar row is as tall as its 40px buttons */
	.ph__toolbar :global(.miso-field .miso-field__control) {
		height: 40px;
	}

	.ph__toolbar :global(.miso-segmented .miso-segmented__item) {
		height: 36px;
		font: var(--miso-font-ui-13-med);
	}

	/* on a narrow screen nothing leaves the header: a long title wraps, the toolbar moves under it and wraps too */
	@media (max-width: 1023.98px) {
		.ph__name,
		.ph__toolbar {
			flex-wrap: wrap;
		}

		.ph__title {
			white-space: normal;
			overflow-wrap: anywhere;
		}

		.ph__toolbar {
			justify-content: flex-end;
			min-width: 0;
		}

		.ph__toolbar > :global(*) {
			min-width: 0;
			max-width: 100%;
		}
	}

	/* ── tabs (.headerConfig__tabs{padding-left:20px;height:34px}) ── */
	.ph__tabs {
		display: flex;
		height: 34px;
		padding-left: 20px;
		/* on a phone a long row of tabs scrolls sideways */
		overflow: auto hidden;
		scrollbar-width: none;
		white-space: nowrap;
		/* live headerConfig flavor of the lib Tabs */
		--miso-tabs-gap: 4px;
		--miso-tabs-height: 34px;
		--miso-tabs-item-pad: 0 6px;
		--miso-tabs-font: var(--miso-font-ui-14-reg);
		--miso-tabs-color: var(--miso-txt-tertiary);
		--miso-tabs-color-hover: var(--miso-txt-secondary);
		--miso-tabs-color-active: var(--miso-txt-accent);
		--miso-tabs-bar: var(--miso-hlt-b-invert);
		--miso-tabs-bar-inset: 0px;
	}

	/* no tab in the row: none was passed, or the snippet rendered nothing */
	.ph__tabs:not(:has(> :global(*))) {
		height: 8px;
	}
</style>
