<script lang="ts">
	import { page } from '$app/state';
	import { Tabs } from '#lib/ui/index.js';
	import { tabsOf } from '#lib/shell/nav.js';
	import { leftHrefs, viewerOf } from '#lib/shell/leftovers.svelte.js';
	import { m } from '#lib/paraglide/messages.js';

	// The kinds of identity providers, one page each: OIDC is this one, an edition with modules adds the others
	// (NavItem.tabOf). A page that has this row needs nothing else for it.
	const OIDC = '/settings/sso';

	const options = $derived.by(() => {
		const viewer = viewerOf(page.data.session);
		const f = page.data.features;
		const others = tabsOf(OIDC, { features: f.features, left: leftHrefs(viewer, f) }, viewer.role);
		return [{ href: OIDC, label: m.sso_tab_oidc }, ...others].map(({ href, label }) => ({ value: href, href, label: label() }));
	});
</script>

{#if options.length > 1}
	<Tabs {options} value={page.url.pathname} />
{/if}
