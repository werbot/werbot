<script lang="ts">
	import { onMount } from 'svelte';
	import { Button, SettingsCard, Skeleton, Toggle, toast } from '#lib/ui/index.js';
	import { settings } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { enforceError } from './ssoEnforced.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import { m } from '#lib/paraglide/messages.js';

	// whether single sign-on is required, for the page; absent until the card has read it
	let { required = $bindable() }: { required?: boolean } = $props();

	let saved = $state(false);
	let value = $state(false);
	let loaded = $state(false);
	let failed = $state(false);

	function show(on: boolean) {
		required = saved = value = on;
	}

	async function load() {
		failed = false;
		try {
			show((await settings.getSettings({})).settings?.ssoEnforced ?? false);
			loaded = true;
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	// the server refuses to turn it on without an enabled identity provider
	async function save(e: SubmitEvent) {
		e.preventDefault();
		try {
			const res = await settings.updateSettings({ settings: { ssoEnforced: value }, updateMask: { paths: ['sso_enforced'] } });
			show(res.settings?.ssoEnforced ?? false);
			toast({ tone: 'success', text: m.settings_saved() });
		} catch (err) {
			failToast(enforceError(err));
		}
	}

	onMount(load);
</script>

<SettingsCard icon="shield" title={m.settings_sso_enforced()}>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={2} />
	{:else}
		<form onsubmit={save}>
			<Toggle bind:checked={value}>{m.settings_sso_enforced_toggle()}</Toggle>
			<p class="hint">{m.settings_sso_enforced_hint()}</p>
			<div><Button size={40} type="submit" variant="solid" disabled={value === saved}>{m.settings_save()}</Button></div>
		</form>
	{/if}
</SettingsCard>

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
