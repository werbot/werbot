<script lang="ts">
	import { page } from '$app/state';
	import { Button } from '#lib/ui/index.js';
	import { gateways } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { fmt } from '#lib/format.js';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { serverInfo } from '#lib/version.js';
	import { inClusterHelm } from '../kube.js';

	interface Props {
		/** the pool the token enrolls into */
		gatewayId: string;
		/** undefined while a group mapping is invalid: no command then */
		groups: string[] | undefined;
	}

	let { gatewayId, groups }: Props = $props();

	const info = serverInfo();
	const edition = $derived(page.data.features.edition);
	// the chart and the image follow the edition and the version of this server
	const ready = $derived(!info.failed && !!info.version && !!edition);
	// no token is asked for while no command can be made of it
	const possible = $derived(ready && !!groups && !!inClusterHelm(location.origin, '', info.version, edition));
	// the token lives only in this state, and only for the pool it was made for
	let created = $state.raw<{ gatewayId: string; token: string; expires: string }>();
	let busy = $state(false);
	const token = $derived(created?.gatewayId === gatewayId ? created.token : '');
	const command = $derived(possible && token ? inClusterHelm(location.origin, token, info.version, edition, groups) : undefined);
	const status = $derived.by(() => {
		if (!groups) return m.resources_kube_helm_invalid_groups();
		if (info.failed) return m.version_unavailable();
		if (!ready) return '';
		if (!possible) return m.resources_kube_helm_unavailable();
		return command ? m.resources_kube_token_hint({ time: created!.expires }) : m.resources_kube_install_hint();
	});

	async function createToken() {
		busy = true;
		try {
			const pool = gatewayId;
			const res = await gateways.createJoinToken({ gatewayId: pool, maxUses: 1 });
			created = { gatewayId: pool, token: res.token, expires: fmt(res.expiresAt) };
		} catch (e) {
			failToast(e);
		} finally {
			busy = false;
		}
	}
</script>

<div class="install">
	<div class="head">
		<Button type="button" scheme="g" variant="plain" size={40} iconLeft="key" disabled={!possible || busy} onclick={createToken}>
			{m.resources_kube_join_token()}
		</Button>
		<!-- always in the document: a screen reader announces a change of text, not a new region -->
		<p class="hint" role="status">{status}</p>
	</div>
	{#if command}
		<CopyKey line value={command} label={m.gateways_copy()} failed={m.gateways_copy_failed()} />
	{/if}
</div>

<style>
	.install {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.head {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-12);
	}

	.hint {
		flex: 1;
		min-width: 200px;
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
