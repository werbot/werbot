<script lang="ts">
	import { Badge, PropertyRow, SettingsCard } from '#lib/ui/index.js';
	import { fmt } from '#lib/format.js';
	import type { Installation } from '#lib/gen/werbot/v1/system_pb.js';
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import { confirmCommand, gatewayLine } from '#lib/instance/held.svelte.js';
	import { m } from '#lib/paraglide/messages.js';

	// email: of the instance admin who looks at it
	let { installation, stopped, email }: { installation: Installation; stopped: boolean; email: string } = $props();

	const reasons: Record<string, () => string> = {
		changed: m.instance_held_reason_changed,
		never_confirmed: m.instance_held_reason_never,
		switched_off: m.instance_held_reason_off
	};
	const marks: Record<string, () => string> = {
		cluster: m.instance_held_mark_cluster,
		database: m.instance_held_mark_database,
		table: m.instance_held_mark_table,
		address: m.instance_held_mark_address
	};
	const moved = $derived(installation.changed.includes('address'));
</script>

<SettingsCard icon="shield" title={m.instance_held_title()}>
	{#snippet actions()}
		<Badge tone={stopped ? 'alert' : 'base'}>{stopped ? m.instance_held_stopped() : m.instance_held_running()}</Badge>
	{/snippet}
	<div class="body">
		{#if stopped}
			<p>{reasons[installation.reason]?.()}</p>
			{#if installation.reason === 'switched_off' && installation.unconfirmed}<p>{m.instance_held_reason_off_unconfirmed()}</p>{/if}
			<p>{m.instance_held_restored()}</p>
		{/if}
		<div class="facts">
			<PropertyRow label={m.instance_held_address()}><span class="any">{installation.address}</span></PropertyRow>
			{#if moved}<PropertyRow label={m.instance_held_address_before()}><span class="any">{installation.confirmedAddress}</span></PropertyRow>{/if}
			{#if installation.changed.length > 0}
				<PropertyRow label={m.instance_held_changed()}>{installation.changed.map((c) => marks[c]?.() ?? c).join(', ')}</PropertyRow>
			{/if}
			{#if stopped}<PropertyRow label={m.instance_held_since()}>{fmt(installation.stoppedSince)}</PropertyRow>{/if}
		</div>
		{#if installation.gateways}
			<p>{gatewayLine(installation.gateways, new Date())}</p>
			{#if installation.gateways.expired > 0}<p>{m.instance_held_expired({ count: Number(installation.gateways.expired) })}</p>{/if}
		{/if}
		{#if installation.unconfirmed}
			<p>{m.instance_held_command()}</p>
			<CopyKey value={confirmCommand(email)} />
		{/if}
		{#if installation.clusterUnchecked}<p>{m.instance_held_cluster()}</p>{/if}
	</div>
</SettingsCard>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.facts {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-04);
	}

	p {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	/* a host name may be long and without a space */
	.any {
		overflow-wrap: anywhere;
	}
</style>
