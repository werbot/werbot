<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Banner } from '#lib/ui/index.js';
	import { organizations } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { domainNeeded } from '#lib/orgdomains/domains.js';
	import { m } from '#lib/paraglide/messages.js';

	// for the pages of identity providers and SCIM: tells beforehand that new people will be refused
	let needed = $state(false);

	onMount(() => domainNeeded(page.data.features?.plan, () => organizations.listDomains({})).then((n) => (needed = n), failToast));
</script>

{#if needed}
	<Banner tone="warning">
		{m.domains_needed()}
		<a href="/settings/domains">{m.domains_needed_link()}</a>
	</Banner>
{/if}
