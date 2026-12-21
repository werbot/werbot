<script lang="ts">
	import { Button, InfoBlock, Tabs } from '#lib/ui/index.js';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { dockerCommand, helmCommand, installCommand } from './install.js';

	interface Props {
		webURL: string;
		token: string;
		hostToken?: string;
		version: string;
		edition: string;
		// the edition and the version of this server are known: Docker and Helm need both
		ready: boolean;
		tab: string;
	}

	let { webURL, token, hostToken, version, edition, ready, tab = $bindable() }: Props = $props();

	const options = [
		{ value: 'linux', label: m.gateways_new_tab_linux() },
		{ value: 'docker', label: m.gateways_new_tab_docker() },
		{ value: 'kubernetes', label: m.gateways_new_tab_kubernetes() }
	];
	// a gateway in a container accepts http:// only for loopback, and that is the container
	const insecure = $derived(webURL.startsWith('http://'));
	const linux = $derived(installCommand(webURL, token, hostToken));
</script>

{#snippet container(command: string | undefined, hint: string, retry: string)}
	{#if !ready}
		<p class="hint">{m.gateways_new_info_failed()}</p>
	{:else if !command}
		<p class="hint">{m.gateways_new_ee_dev({ version })}</p>
	{:else}
		<p class="hint">{hint}</p>
		{#if insecure}<p class="hint">{m.gateways_new_http_note()}</p>{/if}
		<CopyKey value={command} label={m.gateways_copy()} failed={m.gateways_copy_failed()} />
		<p class="hint">{retry}</p>
	{/if}
{/snippet}

<Tabs {options} bind:value={tab} />
<div class="panel" role="tabpanel" aria-label={options.find((o) => o.value === tab)?.label}>
	{#if tab === 'linux'}
		{#if edition === 'enterprise'}
			<InfoBlock tone="notice" icon="exclam_triangle-line" title={m.gateways_new_ee_title()}>
				{m.gateways_new_ee_note()}
				{#snippet actions()}
					<Button size={40} scheme="g" variant="outline" onclick={() => (tab = 'docker')}>{m.gateways_new_tab_docker()}</Button>
					<Button size={40} scheme="g" variant="outline" onclick={() => (tab = 'kubernetes')}>{m.gateways_new_tab_kubernetes()}</Button>
				{/snippet}
			</InfoBlock>
		{/if}
		{#if linux}
			<p class="hint">{m.gateways_new_linux_hint()}{hostToken ? ` ${m.gateways_new_linux_host_hint()}` : ''}</p>
			<CopyKey value={linux} label={m.gateways_copy()} failed={m.gateways_copy_failed()} />
		{:else}
			<p class="hint">{m.gateways_new_linux_http()}</p>
		{/if}
	{:else if tab === 'docker'}
		{@render container(dockerCommand(webURL, token, version, edition), m.gateways_new_docker_hint(), m.gateways_new_docker_retry())}
	{:else}
		{@render container(helmCommand(webURL, token, version, edition), m.gateways_new_kubernetes_hint(), m.gateways_new_kubernetes_retry())}
	{/if}
</div>

<style>
	.panel {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		padding-top: var(--miso-sp-16);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
</style>
