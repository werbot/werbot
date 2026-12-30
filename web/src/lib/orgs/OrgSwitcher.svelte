<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { MenuItem } from '#lib/ui/index.js';
	import { auth } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { ListMyOrganizationsResponse } from '#lib/gen/werbot/v1/auth_pb.js';
	import { openOrganization, type Org } from './switch.js';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		/** a row was chosen: the menu closes */
		onpick: () => void;
		/** "Create organization" was chosen */
		oncreate: () => void;
	}

	let { onpick, oncreate }: Props = $props();

	let mine = $state<ListMyOrganizationsResponse>();
	// the layout's session: the organization this browser acts in
	const current = $derived<string>(page.data.session?.organization?.id ?? '');
	// one organization and nothing to create: nothing to choose
	const shown = $derived(mine && (mine.restricted || mine.organizations.length > 1 || mine.canCreateOrganization));

	onMount(() => {
		auth.listMyOrganizations({}).then((r) => (mine = r), failToast);
	});

	function pick(org: Org) {
		onpick();
		if (org.id !== current) void openOrganization(org);
	}
</script>

{#if mine && shown}
	<div class="orgs" role="group" aria-label={m.org_switch_label()}>
		<span class="orgs__label" aria-hidden="true">{m.org_switch_label()}</span>
		{#if mine.restricted}
			<p class="orgs__note">{m.org_switch_restricted()}</p>
		{:else}
			{#each mine.organizations as org (org.id)}
				<MenuItem icon="office" iconSize={20} selected={org.id === current} onclick={() => pick(org)}><bdi title={org.name}>{org.name}</bdi></MenuItem>
			{/each}
			{#if mine.canCreateOrganization}
				<MenuItem icon="plus" iconSize={20} onclick={oncreate}>{m.org_create()}</MenuItem>
			{/if}
		{/if}
	</div>
{/if}

<style>
	.orgs {
		display: flex;
		flex-direction: column;
		padding: 0 20px 12px;
	}

	.orgs__label {
		padding: 4px 8px;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.orgs__note {
		margin: 0;
		padding: 4px 8px;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
</style>
