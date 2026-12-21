<script lang="ts">
	import { goto } from '$app/navigation';
	import { Button, Icon, Spinner } from '#lib/ui/index.js';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import { gateways, resources } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { Gateway, GatewayInstance } from '#lib/gen/werbot/v1/gateway_pb.js';
	import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
	import { terminalHref } from '#lib/terminal/socket.js';
	import { m } from '#lib/paraglide/messages.js';
	import { connectedInstance, poolResource } from './onboarding.js';

	const POLL_MS = 3000;
	const HOST_WAIT_MS = 120_000;

	interface Props {
		pool: Gateway;
		// wait for the resource the host registers once the gateway is online
		waitHost: boolean;
		// an enrollment can still arrive (a valid token, or a short while after it ran out)
		listening: boolean;
		instance?: GatewayInstance;
	}

	let { pool, waitHost, listening, instance = $bindable() }: Props = $props();

	let resource = $state<Resource>();
	let late = $state(false);
	let connectedAt = 0;
	let busy = false;
	let warned = false;
	const polling = $derived(instance ? waitHost && !resource && !late : listening);

	async function poll() {
		if (busy) return;
		busy = true;
		try {
			if (!instance) {
				instance = connectedInstance((await gateways.listGateways({})).gateways, pool.id);
				if (instance) connectedAt = Date.now();
			} else {
				resource = poolResource((await resources.listResources({})).resources, pool);
			}
		} catch (e) {
			// one toast, not one per tick
			if (!warned) failToast(e);
			warned = true;
		} finally {
			// also while the calls fail: the wait ends after two minutes
			late = !!instance && !resource && Date.now() - connectedAt > HOST_WAIT_MS;
			busy = false;
		}
	}

	// the timer ends with the page and when there is nothing left to wait for
	$effect(() => {
		if (!polling) return;
		const timer = setInterval(poll, POLL_MS);
		return () => clearInterval(timer);
	});
</script>

<div class="status">
	<div class="lines" role="status">
		{#if !instance}
			{#if listening}<p class="line"><Spinner size={16} />{m.gateways_new_waiting()}</p>{/if}
		{:else}
			<p class="line ok"><Icon name="circle-check" size={20} />{m.gateways_new_connected({ host: instance.hostname, version: instance.version })}</p>
			{#if waitHost && !resource && !late}
				<p class="line"><Spinner size={16} />{m.gateways_new_host_waiting()}</p>
			{:else if resource}
				<p class="line ok"><Icon name="circle-check" size={20} />{m.gateways_new_host_ready({ resource: resource.name })}</p>
			{:else if late}
				<p class="line">{m.gateways_new_host_late()}</p>
			{/if}
		{/if}
	</div>
	{#if resource}
		<CopyKey line value={`werbot ssh ${resource.name}`} label={m.gateways_copy()} failed={m.gateways_copy_failed()} />
		<div><Button size={40} variant="solid" iconLeft="terminal" onclick={() => goto(terminalHref(resource!.name))}>{m.gateways_new_open_terminal()}</Button></div>
	{:else if instance && (!waitHost || late)}
		<div><Button size={40} variant="solid" iconLeft="plus" onclick={() => goto('/resources')}>{m.gateways_new_add_resource()}</Button></div>
	{/if}
</div>

<style>
	.status {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.lines {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.line {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-08);
		margin: 0;
		font: var(--miso-font-ui-14-reg);
		color: var(--miso-txt-secondary);
	}

	.ok {
		color: var(--miso-txt-primary);
	}
</style>
