<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Button, SettingsCard, Skeleton, Toggle, toast } from '#lib/ui/index.js';
	import { instance } from '#lib/api.js';
	import { failToast, refusal, serverText } from '#lib/errors.js';
	import InstallationCard from '#lib/instance/InstallationCard.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	// org_creation: "admins" (instance admins only) or "users" (every signed-in user)
	let saved = $state(false);
	let users = $state(false);
	let loaded = $state(false);
	let failed = $state(false);

	function show(orgCreation = 'admins') {
		saved = users = orgCreation === 'users';
	}

	async function load() {
		failed = false;
		try {
			show((await instance.getInstanceSettings({})).settings?.orgCreation);
			loaded = true;
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	async function save(e: SubmitEvent) {
		e.preventDefault();
		try {
			const res = await instance.updateInstanceSettings({ settings: { orgCreation: users ? 'users' : 'admins' }, updateMask: { paths: ['org_creation'] } });
			show(res.settings?.orgCreation);
			toast({ tone: 'success', text: m.settings_saved() });
		} catch (err) {
			failToast(refusal(serverText(err)));
		}
	}

	onMount(load);
</script>

<PageHeader title={m.instance_settings_title()} />
<PageBody width={720}>
	{#if page.data.features.outbound?.installation}
		<InstallationCard installation={page.data.features.outbound.installation} stopped={page.data.features.outbound.stopped} email={page.data.session.user?.email ?? ''} />
	{/if}
	<SettingsCard icon="workspace_add" title={m.instance_settings_org_creation()}>
		{#if failed}
			<LoadFailed onretry={load} />
		{:else if !loaded}
			<Skeleton variant="text" lines={2} />
		{:else}
			<form onsubmit={save}>
				<Toggle bind:checked={users}>{m.instance_settings_org_creation_users()}</Toggle>
				<p class="hint">{m.instance_settings_org_creation_hint()}</p>
				<div><Button size={40} type="submit" variant="solid" disabled={users === saved}>{m.settings_save()}</Button></div>
			</form>
		{/if}
	</SettingsCard>
</PageBody>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
