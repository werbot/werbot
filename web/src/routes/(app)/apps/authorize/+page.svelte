<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { EmptyState, Spinner } from '#lib/ui/index.js';
	import { oauthConsent } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import { finalRefusal } from '#lib/resources/oidcClient.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let failed = $state(false);
	// an expired or used request, or a changed address: no retry can finish it, only a new sign-in from the application
	let refused = $state<string | null>(null);

	// No consent screen: the server approves only the login request of an application
	// (never a CLI or MCP one), after checking that this session may open it.
	async function approve() {
		failed = false;
		try {
			const { redirectUrl } = await oauthConsent.approveAppAuthRequest({ id: page.url.searchParams.get('id') ?? '' });
			location.replace(redirectUrl);
		} catch (e) {
			refused = finalRefusal(e);
			failToast(refused ?? e);
			failed = true;
		}
	}

	onMount(approve);
</script>

<PageHeader title={m.apps_authorize_title()} breadcrumbs={[{ label: m.resources_title(), href: '/resources' }, { label: m.apps_authorize_title() }]} />
<PageBody>
	{#if refused}
		<EmptyState icon="cloud" title={refused} />
	{:else if failed}
		<LoadFailed onretry={approve} />
	{:else}
		<p class="wait"><Spinner />{m.apps_authorize_redirecting()}</p>
	{/if}
</PageBody>

<style>
	.wait {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-12);
	}
</style>
