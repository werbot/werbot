<script lang="ts">
	import { onDestroy } from 'svelte';
	import { MediaQuery } from 'svelte/reactivity';
	import { afterNavigate, goto, invalidate } from '$app/navigation';
	import { page } from '$app/state';
	import { Avatar, Banner, Toaster } from '#lib/ui/index.js';
	import { auth, system } from '#lib/api.js';
	import { Role } from '#lib/gen/werbot/v1/user_pb.js';
	import { blockedSections, itemFor, navSections, pageSection, roleRedirect, menuAddress, type SectionId } from '#lib/shell/nav.js';
	import { askLeftovers, forgetLeftovers, leftHrefs, mayBeLeft, viewerOf } from '#lib/shell/leftovers.svelte.js';
	import { roleName } from '#lib/features.js';
	import { banners, type ExtBanner } from '#lib/ext/banners.js';
	import { limitBanners } from '#lib/limits.js';
	import { hide, isHidden } from '#lib/hiddenBanner.svelte.js';
	import { heldLines, liveOutbound } from '#lib/instance/held.svelte.js';
	import { m } from '#lib/paraglide/messages.js';
	import OrgBanner from '#lib/orgdata/OrgBanner.svelte';
	import { liveBanners } from '#lib/supportaccess/banners.svelte.js';
	import SupportBanners from '#lib/supportaccess/SupportBanners.svelte';
	import PrimaryMenu from '#lib/shell/PrimaryMenu.svelte';
	import ContextColumn from '#lib/shell/ContextColumn.svelte';
	import StepUpDialog from '#lib/StepUpDialog.svelte';
	import { stepUp } from '#lib/stepup.svelte.js';
	import { rowOpen } from '#lib/rowOpen.js';
	import type { LayoutProps } from './$types';

	let { data, children }: LayoutProps = $props();

	let manager = $derived(data.session.role === Role.OWNER || data.session.role === Role.ADMIN);
	const blocked = $derived(data.session.organizationState === 'blocked');
	// owner, admin or member: the role names of #lib/features
	let role = $derived(roleName(data.session.role));
	// A page of managers that a member reaches inside the app (a link, back, a role that changed): the load, which guards
	// an entry by the address, does not run again. The page is not rendered, so it asks nothing, and its entry of the
	// history is replaced. beforeNavigate would miss a click made while a navigation runs, and would keep back on the page.
	let away = $derived(page.route.id ? roleRedirect(page.url.pathname, role) : '');
	$effect(() => {
		void page.url.pathname; // another such page that commits while the move is under way leads away as well
		if (away) goto(away, { replace: true });
	});
	let viewer = $derived(viewerOf(data.session));
	// after the first paint: the entries of lacking functions show once something of theirs turns out to be left
	$effect(() => {
		void page.url.pathname; // what got no answer is asked again at the next page
		if (blocked) return; // nothing is answered there
		askLeftovers(viewer, data.features);
	});
	// leaving the app, by signing out for one
	onDestroy(forgetLeftovers);
	// a session of support has no console of the installation
	const menu = (left: string[]) => {
		const all = navSections(manager, { features: data.features.features, left }, role, data.session.instanceAdmin && !data.support);
		return blocked ? blockedSections(all) : all;
	};
	const support = liveBanners(
		() => data.session,
		() => auth.getSession({})
	);
	const outbound = liveOutbound(
		() => data.features.outbound,
		async () => (await system.getFeatures({})).outbound,
		() => invalidate('app:features')
	);
	let held = $derived(heldLines(outbound.current, new Date()));
	let sections = $derived(menu(leftHrefs(viewer, data.features)));
	let notices = $derived.by((): ExtBanner[] => {
		void page.url.pathname; // a tab left open past midnight shows what was put away at the next page
		return [
			...limitBanners(data.features, role),
			...banners.map((b) => b(data.features, role, new Date())).filter((b) => b !== null).filter((b) => !(b.hideable && isHidden(b.text)))
		];
	});
	let address = $derived(menuAddress(page.url.pathname));
	let section = $derived(pageSection(sections, menu(mayBeLeft(data.features, role)), address));
	// a page that another address places in the menu has the mark of the rail alone, and keeps its width
	let column = $derived(address === page.url.pathname && section.items.length > 0);
	// the page of a blocked organization says it itself
	let orgNotice = $derived(data.session.organizationState !== 'active' && page.url.pathname !== '/blocked');
	let user = $derived({ name: data.session.user?.name ?? '', email: data.session.user?.email ?? '' });

	// below 1024px the column of a picked section lies over the page
	const narrow = new MediaQuery('max-width: 1023.98px');
	let picked = $state<SectionId>();
	// only once the page of the picked section is shown; the dashboard has no column
	let over = $derived(narrow.current && picked === section.id && column);
	// the pick is forgotten on going back, on a page that does not show it and in a wider window: it never comes up later
	afterNavigate(({ type }) => {
		if (type === 'popstate' || !over) picked = undefined;
	});
	$effect(() => {
		if (!narrow.current) picked = undefined;
	});

	async function logout() {
		await auth.logout({});
		await goto('/login');
	}
</script>

<svelte:document onclick={rowOpen} />

{#snippet profileHeader()}
	<div class="profile wb-me">
		<Avatar name={user.name} size={64} />
		<span class="profile__name">{user.name}</span>
		<span class="profile__email">{user.email}</span>
	</div>
{/snippet}

<div class={['shell', !column && 'shell--bare']}>
	<PrimaryMenu
		{sections}
		active={section.id}
		{user}
		onlogout={logout}
		onpick={(id) => (picked = id)}
		onmenu={() => (picked = undefined)}
	/>
	<!-- above the column and the page: their titles stay level -->
	{#if held.length > 0 || notices.length > 0 || support.list.length > 0 || orgNotice}
		<div class="banners miso-scroll" inert={over}>
			{#if held.length > 0}
				<!-- the time in a line changes each minute: a screen reader does not read that out -->
				<Banner tone="warning">{#each held as line, i (i)}<span class="held" aria-live="off">{line}</span>{/each}</Banner>
			{/if}
			{#if orgNotice}<OrgBanner session={data.session} />{/if}
			<SupportBanners list={support.list} own={data.ownAccesses} />
			{#each notices as b, i (i)}
				<Banner tone={b.tone} onclose={b.hideable ? () => hide(b.text) : undefined} closeLabel={m.banner_hide_until_tomorrow()}>{b.text}</Banner>
			{/each}
		</div>
	{/if}
	{#if column}
		<ContextColumn
			{section}
			current={itemFor(section, page.url.pathname)}
			header={section.id === 'profile' ? profileHeader : undefined}
			open={over}
			onclose={() => (picked = undefined)}
		/>
	{/if}
	<main class="miso-scroll" inert={over}>
		<div class="work">{#if !away}{@render children()}{/if}</div>
	</main>
</div>
<!-- the dialog mounts per step-up, so each one asks the server for its factors afresh -->
{#if stepUp.open}<StepUpDialog />{/if}
<Toaster />

<style>
	.shell {
		--wb-rail: 84px;
		display: grid;
		grid-template-columns: var(--wb-rail) 1fr;
		/* the banners, then the column and the page with the rest of the height */
		grid-template-rows: auto minmax(0, 1fr);
		flex: 1;
		min-height: 0;
	}

	.shell > :global(.pm) {
		grid-row: 1 / -1;
	}

	.shell > :global(.cc),
	main {
		grid-row: 2;
	}

	main {
		display: flex;
		flex-direction: column;
		min-width: 0;
		overflow: auto;
		background: var(--miso-cont-top);
	}

	/* the dashboard has no column and keeps the demo dashboard ground */
	.shell--bare main {
		background: var(--miso-cont-mid);
	}

	.work {
		flex: 1 0 auto;
	}

	/* a page with a screen that fills the height left under its header (PageBody fill) */
	.work:has(> :global(.pb--fill)) {
		display: flex;
		flex-direction: column;
	}

	/* beside the rail at full width; many of them scroll and leave the page its room */
	.banners {
		grid-column: 2 / -1;
		grid-row: 1;
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
		max-height: 40dvh;
		overflow-y: auto;
		padding: var(--miso-sp-12) var(--miso-sp-24);
		border-bottom: 1px solid var(--miso-line-tertiary);
	}

	.held {
		display: block;
	}

	.held + .held {
		margin-top: var(--miso-sp-04);
	}

	/* desktop from 1024px: the context column shows beside the page; below it only the rail stays in the grid */
	@media (min-width: 1024px) {
		.shell:not(.shell--bare) {
			grid-template-columns: var(--wb-rail) 260px 1fr;
		}
	}

	.profile {
		display: flex;
		flex-direction: column;
		align-items: flex-start;
		gap: 2px;
		padding: 0 4px;
	}

	.profile :global(.miso-avatar) {
		margin-bottom: 10px;
		border-radius: 12px;
	}

	.profile__name {
		font: var(--miso-font-ui-16-semi);
		color: var(--miso-txt-accent);
	}

	.profile__email {
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-secondary);
	}

	/* the name cell of a list row: the link or button that opens the row */
	:global(.row-name) {
		font-weight: 600;
		background: none;
		border: 0;
		padding: 0;
		cursor: pointer;
		color: inherit;
		text-decoration: none;
	}

	/* the whole row opens it (rowOpen) */
	:global(tbody tr:has(.row-name)) {
		cursor: pointer;
	}

	:global(.row-name:focus-visible) {
		outline: 2px solid var(--miso-line-accent);
		outline-offset: 2px;
		border-radius: var(--miso-radius-04);
	}
</style>
