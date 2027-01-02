<script lang="ts">
	import type { Snippet } from 'svelte';
	import { afterNavigate } from '$app/navigation';
	import { Icon } from '#lib/ui/index.js';
	import { groupHeading, opensHere, type NavItem, type NavSection } from './nav.js';

	interface Props {
		section: NavSection;
		current?: NavItem;
		header?: Snippet;
		/** lies over the page: on a narrow screen only */
		open: boolean;
		onclose: () => void;
	}

	let { section, current, header, open, onclose }: Props = $props();

	let menu = $state<HTMLElement>();

	// the column opens with a navigation, which takes the focus away: the current page gets it once that is over
	afterNavigate(() => {
		if (open) menu?.querySelector<HTMLElement>('[aria-current="page"]')?.focus();
	});

	// Escape gives the focus back to the section in the rail
	function dismiss() {
		onclose();
		document.querySelector<HTMLElement>('.pm [aria-current="page"]')?.focus();
	}
</script>

<svelte:window
	onkeydown={(e) => {
		if (open && e.key === 'Escape') dismiss();
	}}
/>

{#if open}<div class="cc__backdrop" onclick={onclose} role="presentation"></div>{/if}

<aside class={['cc', open && 'cc--open']}>
	{#if header}
		<div class="cc__header">{@render header()}</div>
	{/if}

	<h2 class="cc__title">{section.label()}</h2>

	<nav bind:this={menu} class="cc__menu">
		{#each section.items as item, i (item.href)}
			{@const heading = groupHeading(section.items, i)}
			{#if heading}<h3 class="cc__group">{heading}</h3>{/if}
			<a
				class={['cc__item', item.href === current?.href && 'cc__item--active']}
				href={item.href}
				aria-current={item.href === current?.href ? 'page' : undefined}
				onclick={(e) => {
					if (opensHere(e)) onclose();
				}}
			>
				<span class="cc__item-ico"><Icon name={item.icon} size={20} /></span>
				<span class="cc__item-in">{item.label()}</span>
			</a>
		{/each}
	</nav>
</aside>

<style>
	/* 260px context column on cont-mid with the right hairline (demo ProjectSidebar .psb) */
	.cc {
		display: flex;
		flex-direction: column;
		min-width: 0;
		background: var(--miso-cont-mid);
		/* a border, not a shadow: the sticky page header must not paint over it */
		border-right: 1px solid var(--miso-line-tertiary);
		overflow: hidden;
	}

	.cc__header {
		display: flex;
		flex-direction: column;
		padding: 24px 20px 0;
	}

	/* .sidebar__head .name{font:ui-22-title-1-bold} */
	.cc__title {
		margin: 0;
		/* on one line with the title of the page: the 34px above its row (PageHeader) and half of what the 40px row has over the line */
		padding: 40px 20px 6px 24px;
		font: var(--miso-font-ui-22-bold);
		color: var(--miso-txt-primary);
		overflow: hidden;
		white-space: nowrap;
		text-overflow: ellipsis;
	}

	.cc__header + .cc__title {
		padding-top: 16px;
	}

	/* .sidebar__menu */
	.cc__menu {
		display: flex;
		flex-direction: column;
		flex: 1;
		padding: 12px 20px 16px;
		overflow-y: auto;
	}

	/* a small caps subheading over a group of items; the first one sits right under the title */
	.cc__group {
		margin: 16px 0 4px;
		padding: 0 var(--miso-sp-08);
		font: var(--miso-font-caption-11-upper);
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--miso-txt-tertiary);
	}

	.cc__group:first-child {
		margin-top: 4px;
	}

	/* as tall as the 40px buttons (miso .sidebar__menu__item is 32px) */
	.cc__item {
		display: flex;
		align-items: center;
		height: 40px;
		flex-shrink: 0;
		margin-bottom: var(--miso-sp-04);
		padding: 0 var(--miso-sp-04);
		border-radius: var(--miso-radius-08);
		font: var(--miso-font-ui-14-reg);
		color: var(--miso-txt-primary);
		text-decoration: none;
		transition: 0.3s;
	}

	/* 20px glyph centered in a 32px box */
	.cc__item-ico {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 32px;
		height: 32px;
		flex-shrink: 0;
		color: var(--miso-txt-secondary);
		transition: color 0.3s;
	}

	.cc__item-in {
		padding: 0 4px 0 6px;
		overflow: hidden;
		white-space: nowrap;
		text-overflow: ellipsis;
	}

	/* hover: violet text on light-violet pill */
	.cc__item:not(.cc__item--active):hover {
		background: var(--miso-hlt-b-pressed);
		color: var(--miso-txt-btn-b);
	}

	.cc__item:not(.cc__item--active):hover .cc__item-ico {
		color: var(--miso-txt-btn-b);
	}

	/* active: solid brand pill, dark text */
	.cc__item--active {
		background: var(--miso-hlt-b-invert);
		color: var(--wb-on-brand);
	}

	.cc__item--active .cc__item-ico {
		color: var(--wb-on-brand);
	}

	.cc__backdrop {
		position: fixed;
		inset: 0 0 0 var(--wb-rail);
		z-index: var(--miso-z-sticky);
		background: var(--miso-overlay);
	}

	/* desktop from 1024px: below it only the rail stays, and the column opens over the page */
	@media (max-width: 1023.98px) {
		.cc {
			display: none;
		}

		.cc--open {
			display: flex;
			position: fixed;
			inset: 0 auto 0 var(--wb-rail);
			z-index: var(--miso-z-sticky);
			width: 260px;
			max-width: calc(100vw - var(--wb-rail));
			box-shadow: var(--miso-shadow-cont-major-outline);
		}
	}
</style>
