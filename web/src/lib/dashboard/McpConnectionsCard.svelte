<script lang="ts">
	import { Badge, Button } from '#lib/ui/index.js';
	import { mcpUpstream } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { MCPConnection } from '#lib/gen/werbot/v1/mcp_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import CellLead from '#lib/CellLead.svelte';
	import DashCard from './DashCard.svelte';
	import type { Slot } from './dashboard';

	/** the oauth mcp resources of the caller; reload runs after a disconnect */
	let { connections, reload }: { connections: Slot<MCPConnection[]>; reload: () => void } = $props();

	let busy = $state('');

	// Connect returns the authorization URL of the upstream server; its callback comes back to the dashboard.
	async function connect(c: MCPConnection) {
		busy = c.resourceId;
		try {
			location.assign((await mcpUpstream.connect({ resourceId: c.resourceId })).authorizeUrl);
		} catch (e) {
			failToast(e);
			busy = '';
		}
	}

	async function disconnect(c: MCPConnection) {
		busy = c.resourceId;
		try {
			await mcpUpstream.disconnect({ resourceId: c.resourceId });
			reload();
		} catch (e) {
			failToast(e);
		}
		busy = '';
	}
</script>

<DashCard title={m.mcp_connections_title()} icon="powerplug" href="/resources" slot={connections}>
	{#snippet children(list)}
		<ul>
			{#each list as c (c.resourceId)}
				<li class="row">
					<CellLead icon="link" size={36}>
						{c.resourceName}
						{#snippet sub()}
							<Badge tone={c.connected ? 'accent' : 'ghost'}>{c.connected ? m.mcp_connections_connected() : m.mcp_connections_not_connected()}</Badge>
							{#if c.scopes.length}{c.scopes.join(' ')}{/if}
						{/snippet}
					</CellLead>
					{#if c.connected}
						<Button size={40} scheme="g" variant="plain" disabled={busy === c.resourceId} onclick={() => disconnect(c)}>{m.mcp_disconnect()}</Button>
					{:else}
						<Button size={40} variant="solid" disabled={busy === c.resourceId} onclick={() => connect(c)}>{m.mcp_connect()}</Button>
					{/if}
				</li>
			{/each}
		</ul>
	{/snippet}
</DashCard>

<style>
	/* the DashRow layout, with a button instead of a link */
	.row {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: var(--miso-sp-12);
		min-height: 52px;
		padding: var(--miso-sp-08) var(--miso-sp-12) var(--miso-sp-08) var(--miso-sp-16);
		list-style: none;
	}
</style>
