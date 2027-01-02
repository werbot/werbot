<script lang="ts">
	import { tick } from 'svelte';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { PropertyRow, Toggle, toast } from '#lib/ui/index.js';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import { gateways } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
	import { m } from '#lib/paraglide/messages.js';

	// reload: loads the pool list again; the switch shows what the list holds, not a copy of it
	let { pool, reload }: { pool: Gateway; reload: () => Promise<void> } = $props();

	const hintId = $props.id();
	let target = $state(false);
	let saving = $state(false);
	let box = $state<HTMLElement>();
	// while a call runs the switch shows the wanted state; afterwards the stored one, also after a failure
	const relay = $derived(saving ? target : pool.relay);

	// UpdateGateway replaces both addresses on every call: send the ones stored now, neither
	// the address form (it may hold unsaved text) nor a list up to 10 s old (it may have lost an edit)
	async function set(on: boolean) {
		const { id } = pool; // the drawer may show another pool before the call ends
		const focused = box?.contains(document.activeElement);
		target = on;
		saving = true;
		try {
			const stored = (await gateways.listGateways({})).gateways.find((g) => g.id === id);
			if (!stored) throw new ConnectError('gateway not found', Code.NotFound);
			await gateways.updateGateway({ id, sshAddress: stored.sshAddress, wsUrl: stored.wsUrl, relay: on });
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(e);
		} finally {
			// a lost answer may have stored the change: read the state back before the switch is free again
			await reload();
			saving = false;
		}
		// the focus left with the disabled switch: give it back only if nothing else took it meanwhile
		if (focused) {
			await tick();
			if (document.activeElement === document.body) box?.querySelector('input')?.focus();
		}
	}
</script>

<div class="relay" bind:this={box}>
	<Toggle data-acts bind:checked={() => relay, set} disabled={saving} aria-describedby={hintId}>{m.gateways_relay_label()}</Toggle>
	<p id={hintId} class="hint">{m.gateways_relay_hint()}</p>
</div>
{#if relay && pool.relayUrl}
	<PropertyRow label={m.gateways_relay_url_label()}>
		<CopyKey line value={pool.relayUrl} label={m.gateways_relay_url_copy()} failed={m.gateways_relay_url_copy_failed()} />
	</PropertyRow>
{/if}

<style>
	.relay {
		margin: var(--miso-sp-08) 0;
	}

	.hint {
		margin: var(--miso-sp-04) 0 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
