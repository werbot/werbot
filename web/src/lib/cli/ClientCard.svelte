<script lang="ts">
	import { Button, Chip, PropertyRow, SettingsCard } from '#lib/ui/index.js';
	import type { AgentLimits } from '#lib/gen/werbot/v1/agent_pb.js';
	import { formatDuration } from '#lib/duration.js';
	import { bytes } from '#lib/format.js';
	import { m } from '#lib/paraglide/messages.js';

	/** a pending CLI sign-in: the loopback request or the device code; an MCP client also names the agent it acts as */
	interface Client {
		clientId: string;
		clientHostname: string;
		clientIp: string;
		scopes: string[];
		clientName?: string;
		agentName?: string;
		limits?: AgentLimits;
	}

	interface Props {
		client: Client;
		/** the CLI hint; an MCP client gets the agent hint */
		hint: (args: { client: string; hostname: string; ip: string }) => string;
		approve: string;
		deny: string;
		/** a decision is in flight: both buttons wait */
		busy?: boolean;
		onapprove: () => void;
		ondeny: () => void;
	}

	let { client, hint, approve, deny, busy = false, onapprove, ondeny }: Props = $props();

	// an MCP client's client_id is the https URL of its metadata document
	const domain = $derived.by(() => {
		try {
			return new URL(client.clientId).host;
		} catch {
			return client.clientId;
		}
	});
</script>

<SettingsCard icon="laptop" title={client.clientName || client.clientHostname || client.clientId}>
	<div class="body">
		{#if client.agentName}
			{@const l = client.limits}
			<div class="props">
				<PropertyRow label={m.cli_authorize_client_domain()}>{domain}</PropertyRow>
				<PropertyRow label={m.cli_authorize_redirect_host()}>{client.clientHostname || '—'}</PropertyRow>
				<PropertyRow label={m.cli_authorize_agent_name()}>{client.agentName}</PropertyRow>
			</div>
			<div class="props">
				<span class="title">{m.cli_authorize_agent_limits()}</span>
				<PropertyRow label={m.agents_limits_max_actions()}>{l?.maxActions ?? '—'}</PropertyRow>
				<PropertyRow label={m.agents_limits_max_duration()}>{formatDuration(l?.maxDuration) || '—'}</PropertyRow>
				<PropertyRow label={m.agents_limits_max_concurrent()}>{l?.maxConcurrent ?? '—'}</PropertyRow>
				<PropertyRow label={m.agents_limits_max_rows()}>{l?.maxRows ?? '—'}</PropertyRow>
				<PropertyRow label={m.agents_limits_max_result_bytes()}>{l ? bytes(l.maxResultBytes) : '—'}</PropertyRow>
			</div>
			<p>{m.cli_authorize_agent_hint({ client: client.clientName || domain, agent: client.agentName })}</p>
		{:else}
			<div class="props">
				<PropertyRow label={m.cli_authorize_client()}>{client.clientId}</PropertyRow>
				<PropertyRow label={m.cli_authorize_host()}>{client.clientHostname || '—'}</PropertyRow>
				<PropertyRow label={m.cli_authorize_ip()}>{client.clientIp || '—'}</PropertyRow>
				<PropertyRow label={m.cli_authorize_scopes()}>
					{#each client.scopes as s (s)}<Chip>{s}</Chip>{:else}—{/each}
				</PropertyRow>
			</div>
			<p>{hint({ client: client.clientId, hostname: client.clientHostname || '—', ip: client.clientIp || '—' })}</p>
		{/if}
		<div class="actions">
			<Button size={40} variant="solid" disabled={busy} onclick={onapprove}>{approve}</Button>
			<Button size={40} scheme="g" variant="plain" disabled={busy} onclick={ondeny}>{deny}</Button>
		</div>
	</div>
</SettingsCard>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-16);
	}

	.props {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-04);
	}

	.title {
		font: var(--miso-font-ui-13-semi);
	}

	p {
		margin: 0;
	}

	.actions {
		display: flex;
		gap: var(--miso-sp-08);
	}
</style>
