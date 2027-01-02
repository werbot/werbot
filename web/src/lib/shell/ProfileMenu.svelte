<script lang="ts">
	import { onMount } from 'svelte';
	import { afterNavigate } from '$app/navigation';
	import { fade, scale } from 'svelte/transition';
	import { cubicOut } from 'svelte/easing';
	import { prefersReducedMotion } from 'svelte/motion';
	import { Avatar, Icon, MenuItem } from '#lib/ui/index.js';
	import OrgCreateModal from '#lib/orgs/OrgCreateModal.svelte';
	import OrgSwitcher from '#lib/orgs/OrgSwitcher.svelte';
	import { onOrgSwitched } from '#lib/orgs/switch.js';
	import { m } from '#lib/paraglide/messages.js';
	import type { NavItem } from './nav.js';

	interface Props {
		open: boolean;
		user: { name: string; email: string };
		/** the pages of the profile section */
		items: NavItem[];
		onlogout: () => void;
		/** gets focus back when the menu is dismissed (Escape, outside click) */
		trigger?: HTMLElement;
	}

	let { open = $bindable(), user, items, onlogout, trigger }: Props = $props();

	const close = () => (open = false);
	const duration = (ms: number) => (prefersReducedMotion.current ? 0 : ms);
	let creating = $state(false);

	// another tab switched the organization: this one acts there from its next request
	onMount(() => onOrgSwitched(() => location.reload()));

	// the backdrop leaves the rail clickable: a rail click navigates, so the menu must not stay open
	afterNavigate(close);

	function dismiss() {
		close();
		trigger?.focus();
	}

	// focus lands on the first item when the menu opens
	const focusFirst = (node: HTMLElement) => node.querySelector<HTMLElement>('[role="menuitem"]')?.focus();
</script>

<svelte:window
	onkeydown={(e) => {
		if (open && e.key === 'Escape') dismiss();
	}}
/>

{#if open}
	<div class="pfm__backdrop" onclick={dismiss} role="presentation" transition:fade={{ duration: duration(200) }}></div>

	<div {@attach focusFirst} class="pfm miso-scroll" transition:scale={{ duration: duration(150), start: 0.95, easing: cubicOut }}>
		<!-- ── head (.menu__head-profile) ─────────── -->
		<header class="pfm__head">
			<span class="pfm__avatar wb-me"><Avatar name={user.name} size={48} /></span>
			<div class="pfm__who">
				<span class="pfm__name">{user.name}</span>
				<span class="pfm__email">{user.email}</span>
			</div>
		</header>

		<div class="pfm__menu" role="menu">
			<OrgSwitcher
				onpick={close}
				oncreate={() => {
					close();
					creating = true;
				}}
			/>
			<div class="pfm__group">
				{#each items as item (item.href)}
					<MenuItem icon={item.icon} iconSize={20} href={item.href} onclick={close}>{item.label()}</MenuItem>
				{/each}
			</div>

			<!-- ── footer (.menu__foot-profile) ───────── -->
			<footer class="pfm__foot">
				<button
					type="button"
					role="menuitem"
					class="pfm__logout"
					onclick={() => {
						close();
						onlogout();
					}}
				>
					{m.auth_logout()}
					<Icon name="logout" size={16} />
				</button>
			</footer>
		</div>
	</div>
{/if}

{#if creating}<OrgCreateModal onclose={() => (creating = false)} />{/if}

<style>
	.pfm__backdrop {
		position: fixed;
		inset: 0;
		left: var(--wb-rail);
		z-index: var(--miso-z-dropdown);
		/* the page behind is dimmed as under a dialog, and blurred */
		background: var(--miso-overlay);
		backdrop-filter: blur(2px);
	}

	/* #sidebarProfileMenu — white rounded card anchored to the profile tile of the rail, beside it */
	.pfm {
		position: fixed;
		left: var(--wb-rail);
		bottom: 26px;
		z-index: var(--miso-z-dropdown);
		display: flex;
		flex-direction: column;
		width: 280px;
		max-width: calc(100vw - var(--wb-rail));
		/* a low screen scrolls the menu: as much room above it as below */
		max-height: calc(100dvh - 52px);
		overflow-y: auto;
		border-radius: 16px;
		background: var(--miso-menu-cont);
		box-shadow: var(--miso-shadow-mod-minor);
		transform-origin: left bottom;
	}

	/* live profile menu rows: gap 8, pad 4/8 */
	.pfm :global(.miso-menu-item) {
		gap: 8px;
		padding: 4px 8px;
	}

	/* .menu__head-profile{padding:8px 20px 12px;gap:12px} */
	.pfm__head {
		display: flex;
		align-items: center;
		gap: 12px;
		padding: 12px 20px;
	}

	/* .av_nm{border-radius:8px} */
	.pfm__avatar :global(.miso-avatar) {
		border-radius: 8px;
	}

	.pfm__who {
		display: flex;
		flex: 1;
		flex-direction: column;
		gap: 2px;
		min-width: 0;
	}

	/* .menu__head-profile .name{font:ui-18-title-2-semi;color:txt-accent} */
	.pfm__name,
	.pfm__email {
		padding: 0 4px;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.pfm__name {
		font: var(--miso-font-ui-18-semi);
		color: var(--miso-txt-accent);
	}

	.pfm__email {
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-secondary);
	}

	.pfm__group {
		display: flex;
		flex-direction: column;
		padding: 0 20px 16px;
	}

	/* ── footer (.menu__foot-profile{padding:20px;border-top:1px}) ── */
	.pfm__foot {
		display: flex;
		justify-content: flex-end;
		padding: 12px 20px 16px;
		border-top: 1px solid var(--miso-line-primary);
	}

	.pfm__logout {
		display: inline-flex;
		align-items: center;
		gap: 6px;
		height: 40px;
		padding: 0 var(--miso-sp-12);
		border: 0;
		border-radius: var(--miso-radius-08);
		background: none;
		font: var(--miso-font-ui-14-reg);
		color: var(--miso-txt-secondary);
		cursor: pointer;
	}

	.pfm__logout :global(.miso-icon) {
		color: var(--miso-txt-alert);
	}

	.pfm__logout:hover {
		background: var(--miso-menu-item-hover);
	}
</style>
