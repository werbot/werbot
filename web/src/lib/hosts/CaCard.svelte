<script lang="ts">
	import { Badge, Button, PropertyRow, SettingsCard, Toggle, toast } from '#lib/ui/index.js';
	import { cas } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { fmt } from '#lib/format.js';
	import type { OrgCA } from '#lib/gen/werbot/v1/ca_pb.js';
	import { rotationNeedsForce } from './hosts.js';
	import CopyKey from './CopyKey.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let { ca = $bindable() }: { ca: OrgCA } = $props();

	let force = $state(false);
	let busy = $state(false);
	const rotating = $derived(ca.rotationState === 'rotating');
	const needsForce = $derived(rotating && rotationNeedsForce(ca, new Date()));

	async function step(run: () => Promise<{ ca?: OrgCA }>) {
		busy = true;
		try {
			const res = await run();
			if (res.ca) ca = res.ca;
			force = false;
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(e);
		}
		busy = false;
	}

	const start = () => step(() => cas.startRotation({ purpose: ca.purpose }));
	const finish = () => step(() => cas.finishRotation({ purpose: ca.purpose, force: needsForce && force }));
</script>

<SettingsCard icon="locker" title={ca.purpose === 'target' ? m.ca_target() : m.ca_host()}>
	<div class="body">
		<p class="hint">{ca.purpose === 'target' ? m.ca_target_hint() : m.ca_host_hint()}</p>
		<PropertyRow label={m.ca_state()}>
			<Badge tone={rotating ? 'accent' : 'ghost'}>{rotating ? m.ca_state_rotating() : m.ca_state_standby()}</Badge>
		</PropertyRow>
		<PropertyRow label={m.ca_generation()}>{ca.generation}</PropertyRow>
		{#if rotating}
			<PropertyRow label={m.ca_hosts_pending()}>{ca.hostsPending}</PropertyRow>
			<PropertyRow label={m.ca_rotation_started()}>{fmt(ca.rotationStartedAt)}</PropertyRow>
		{/if}
		<PropertyRow label={m.ca_public_key()}><CopyKey value={ca.publicKey} /></PropertyRow>
		{#if ca.nextPublicKey}
			<PropertyRow label={m.ca_next_key()}><CopyKey value={ca.nextPublicKey} /></PropertyRow>
		{/if}
		{#if rotating}
			{#if needsForce}<Toggle bind:checked={force}>{m.ca_force()}</Toggle>{/if}
			<div><Button size={40} variant="solid" disabled={busy || (needsForce && !force)} onclick={finish}>{m.ca_finish_rotation()}</Button></div>
		{:else}
			<div><Button size={40} variant="solid" disabled={busy} onclick={start}>{m.ca_start_rotation()}</Button></div>
		{/if}
	</div>
</SettingsCard>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.body :global(.miso-property__value) {
		flex: 1;
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
