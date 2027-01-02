<script lang="ts">
	import { Badge, Label } from '#lib/ui/index.js';
	import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import OnlineBar from '#lib/gateways/OnlineBar.svelte';
	import { connectorTypes } from '#lib/gateways/connectors.js';
	import { typeLabel } from '#lib/resources/icons.js';
	import DashCard from './DashCard.svelte';
	import DashRow from './DashRow.svelte';
	import type { Slot } from './dashboard';

	let { pools }: { pools: Slot<Gateway[]> } = $props();
</script>

<DashCard
	title={m.dashboard_pools()}
	icon="shield"
	href="/resources/gateways"
	slot={pools}
	count={pools.state === 'ok' && pools.value.length ? String(pools.value.length) : undefined}
	empty={{ icon: 'shield', title: m.gateways_empty() }}
>
	{#snippet children(list)}
		<ul>
			{#each list as g (g.id)}
				<DashRow href="/resources/gateways" title={g.name} icon="hub">
					{#snippet meta()}
						{#each connectorTypes(g.connectors) as c (c)}<Label variant="soft" size={16}>{typeLabel(c)}</Label>{:else}—{/each}
					{/snippet}
					{#snippet trail()}
						<Badge tone={g.online ? 'accent' : 'ghost'}>{g.online ? m.gateways_online() : m.gateways_offline()}</Badge>
						<OnlineBar instances={g.instances} />
					{/snippet}
				</DashRow>
			{/each}
		</ul>
	{/snippet}
</DashCard>

