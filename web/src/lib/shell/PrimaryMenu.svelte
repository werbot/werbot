<script lang="ts">
	import { Avatar, Icon, Tooltip, resolveIcon } from '#lib/ui/index.js';
	import type { IconName } from '#lib/ui/index.js';
	import { m } from '#lib/paraglide/messages.js';
	import { opensHere, type NavSection, type SectionId } from './nav.js';
	import ProfileMenu from './ProfileMenu.svelte';

	interface Props {
		sections: NavSection[];
		active: SectionId;
		user: { name: string; email: string };
		onlogout: () => void;
		/** a section was chosen to open in this tab */
		onpick: () => void;
		/** the avatar was pressed */
		onmenu: () => void;
	}

	let { sections, active, user, onlogout, onpick, onmenu }: Props = $props();

	let profileOpen = $state(false);
	let avatar = $state<HTMLButtonElement>();
	let rail = $derived(sections.filter((s) => s.id !== 'profile'));
	let profileItems = $derived(sections.find((s) => s.id === 'profile')?.items ?? []);

	// the solid variant marks the active item, when the icon set has one
	const activeIcon = (name: IconName): IconName => (resolveIcon(`${name}-solid`) ? `${name}-solid` : name);
</script>

<aside class="pm">
	<a class="pm__head" href="/" aria-label="Werbot"><img src="/logo.svg" alt="" width="28" height="15" /></a>

	<nav class="pm__content">
		{#each rail as section (section.id)}
			<a
				class={['pm__item', active === section.id && 'pm__item--active']}
				href={section.href}
				aria-current={active === section.id ? 'page' : undefined}
				data-sveltekit-keepfocus
				onclick={(e) => {
					if (opensHere(e)) onpick();
				}}
			>
				<Icon name={active === section.id ? activeIcon(section.icon) : section.icon} size={20} />
				<span>{section.label()}</span>
			</a>
		{/each}
	</nav>

	<div class="pm__foot">
		<Tooltip text={user.name} placement="right">
			<button
				bind:this={avatar}
				type="button"
				class={['pm__profile wb-me', (profileOpen || active === 'profile') && 'pm__profile--active']}
				aria-label={m.nav_profile()}
				aria-haspopup="menu"
				aria-expanded={profileOpen}
				onclick={() => {
					profileOpen = !profileOpen;
					onmenu();
				}}
			>
				<Avatar name={user.name} size={24} />
			</button>
		</Tooltip>
	</div>
</aside>

<ProfileMenu bind:open={profileOpen} {user} items={profileItems} {onlogout} trigger={avatar} />

<style>
	/* .primaryMenu__wrapper{background:sidebar-cont-base} */
	.pm {
		display: flex;
		flex-direction: column;
		justify-content: space-between;
		align-items: center;
		width: var(--wb-rail);
		height: 100%;
		min-height: 0;
		background: var(--miso-sidebar-base);
	}

	.pm__content {
		display: flex;
		flex-direction: column;
		align-items: center;
		gap: 4px;
		align-self: stretch;
		flex: 1;
		min-height: 0;
		overflow-y: auto;
		/* a visible bar would take the items' width and hardly shows on the dark rail */
		scrollbar-width: none;
	}

	/* .primaryMenu__head{40px;padding:12px;margin-bottom:10px} */
	.pm__head {
		display: flex;
		align-items: center;
		justify-content: center;
		width: 40px;
		height: 40px;
		margin: 12px 0 10px;
		border-radius: 12px;
	}

	/* icon over caption; the items keep their height when the rail is low, and the list scrolls */
	.pm__item {
		display: flex;
		flex-direction: column;
		flex-shrink: 0;
		align-items: center;
		justify-content: center;
		gap: 4px;
		width: 74px;
		height: 52px;
		border: 1px solid transparent;
		border-radius: 8px;
		box-sizing: border-box;
		font: var(--miso-font-ui-11-reg);
		color: var(--miso-sidebar-ico-base);
		text-decoration: none;
		transition: all 0.3s ease-in;
	}

	.pm__item:hover:not(.pm__item--active) {
		background: var(--miso-sidebar-hover);
		color: var(--miso-sidebar-ico-hover);
	}

	.pm__head:focus-visible,
	.pm__item:focus-visible,
	.pm__profile:focus-visible {
		outline: 2px solid var(--miso-sidebar-ico-active);
		outline-offset: 2px;
	}

	/* inward: the scrolling list would clip an outer ring */
	.pm__item:focus-visible {
		outline-offset: -2px;
	}

	.pm__item--active {
		background: var(--miso-sidebar-active);
		box-shadow: 0 0 3px 0 var(--miso-dark-a20) inset;
		color: var(--miso-sidebar-ico-active);
	}

	/* .primaryMenu__foot{width:48px;margin:16px auto} */
	.pm__foot {
		display: flex;
		flex-direction: column;
		align-items: center;
		width: 48px;
		margin: 16px auto;
	}

	.pm__profile {
		display: flex;
		align-items: center;
		justify-content: center;
		width: 36px;
		height: 36px;
		border: 0;
		border-radius: 8px;
		background: none;
		cursor: pointer;
		transition: all 0.1s ease-in;
	}

	.pm__profile:hover:not(.pm__profile--active) {
		background: var(--miso-sidebar-hover);
	}

	.pm__profile--active {
		background: var(--miso-sidebar-active);
		box-shadow: 0 0 3px 0 var(--miso-dark-a20) inset;
	}
</style>
