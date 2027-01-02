<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { Banner, toast } from '#lib/ui/index.js';
	import { audit, auditSinks, gateways, mcpUpstream, resources, sessions, sshKeys } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { AuditEvent } from '#lib/gen/werbot/v1/audit_pb.js';
	import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
	import type { MCPConnection } from '#lib/gen/werbot/v1/mcp_pb.js';
	import type { AccessibleResource, Resource } from '#lib/gen/werbot/v1/resource_pb.js';
	import { type ListSessionsResponse, type Session, SessionStatus } from '#lib/gen/werbot/v1/session_pb.js';
	import type { SSHKey } from '#lib/gen/werbot/v1/ssh_key_pb.js';
	import { Role } from '#lib/gen/werbot/v1/user_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { getLocale } from '#lib/paraglide/runtime.js';
	import { serverInfo } from '#lib/version.js';
	import FailingBanner from '#lib/auditsinks/FailingBanner.svelte';
	import { failingNames } from '#lib/auditsinks/sink.js';
	import AppsCard from '#lib/dashboard/AppsCard.svelte';
	import DashCounters from '#lib/dashboard/DashCounters.svelte';
	import EventsCard from '#lib/dashboard/EventsCard.svelte';
	import HealthCard from '#lib/dashboard/HealthCard.svelte';
	import KeysCard from '#lib/dashboard/KeysCard.svelte';
	import McpConnectionsCard from '#lib/dashboard/McpConnectionsCard.svelte';
	import PoolsCard from '#lib/dashboard/PoolsCard.svelte';
	import SessionsCard from '#lib/dashboard/SessionsCard.svelte';
	import TerminalsCard from '#lib/dashboard/TerminalsCard.svelte';
	import { appsOf, mcpCallback, onlineCount, onlyKind, type Slot } from '#lib/dashboard/dashboard.js';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();

	const loading = { state: 'loading' } as const;
	const load = <T,>(get: () => Promise<T>, set: (s: Slot<T>) => void): void => {
		set(loading);
		get().then(
			(value) => set({ state: 'ok', value }),
			(e) => {
				failToast(e);
				set({ state: 'error', retry: () => load(get, set) });
			}
		);
	};

	const manager = $derived(data.session.role === Role.OWNER || data.session.role === Role.ADMIN);
	const date = new Date().toLocaleDateString(getLocale(), { weekday: 'long', day: 'numeric', month: 'long' });

	const info = serverInfo();
	let active = $state<Slot<ListSessionsResponse>>(loading);
	let recent = $state<Slot<Session[]>>(loading);
	let res = $state<Slot<Resource[]>>(loading);
	let pools = $state<Slot<Gateway[]>>(loading);
	let events = $state<Slot<AuditEvent[]>>(loading);
	let keys = $state<Slot<SSHKey[]>>(loading);
	let terminals = $state<Slot<AccessibleResource[]>>(loading);
	let appList = $state<Slot<AccessibleResource[]>>(loading);
	let mcp = $state<Slot<MCPConnection[]>>(loading);
	const loadMcp = () => load(() => mcpUpstream.listConnections({}).then((r) => r.connections), (s) => (mcp = s));

	let mcpError = $state('');
	// audit export sinks failing for over an hour (owners and admins)
	let failingSinks = $state<string[]>([]);

	onMount(() => {
		// the upstream authorization callback comes back with ?mcp_connected= or ?mcp_error=: read once, then dropped so a reload or bookmark does not repeat it
		const { searchParams } = page.url;
		if (searchParams.has('mcp_connected') || searchParams.has('mcp_error')) {
			const notice = mcpCallback(searchParams);
			if (notice.connected) toast({ tone: 'success', text: m.mcp_connected({ name: notice.connected }) });
			mcpError = notice.error;
			goto(page.url.pathname, { replace: true, shallow: true });
		}
		loadMcp();
		load(() => sessions.listSessions({ status: SessionStatus.ACTIVE, pageSize: 1 }), (s) => (active = s)); // only its totals
		load(() => sessions.listSessions({ pageSize: 5 }).then((r) => r.sessions), (s) => (recent = s));
		// one call feeds both cards; a retry refills both
		load(
			() => resources.listAccessibleResources({}).then((r) => r.resources.filter((x) => x.allowed)),
			(s) => {
				terminals = onlyKind(s, 'terminal');
				appList = appsOf(s, data.support);
			}
		);
		if (manager) {
			load(() => resources.listResources({}).then((r) => r.resources), (s) => (res = s));
			load(() => gateways.listGateways({}).then((r) => r.gateways), (s) => (pools = s));
			load(() => audit.listEvents({ pageSize: 5 }).then((r) => r.events), (s) => (events = s));
			auditSinks.list({}).then((r) => (failingSinks = failingNames(r.sinks)), failToast);
		} else {
			load(() => sshKeys.listSSHKeys({}).then((r) => r.keys), (s) => (keys = s));
		}
	});

	// a failed call shows '—' instead of a number
	const counters = $derived.by(() => {
		const num = <T,>(s: Slot<T>, f: (v: T) => string) => (s.state === 'ok' ? f(s.value) : '—');
		const running = [{ loading: active.state === 'loading', value: num(active, (v) => String(v.total - v.gatewayAway)), label: m.dashboard_active_sessions() }];
		if (active.state === 'ok' && active.value.gatewayAway) running.push({ loading: false, value: String(active.value.gatewayAway), label: m.dashboard_gateway_away() });
		return manager
			? [
					...running,
					{ loading: res.state === 'loading', value: num(res, (v) => String(v.length)), label: m.dashboard_resources() },
					{ loading: pools.state === 'loading', value: num(pools, (v) => `${onlineCount(v).online}/${v.length}`), label: m.dashboard_pools_online() }
				]
			: [
					...running,
					{ loading: keys.state === 'loading', value: num(keys, (v) => String(v.length)), label: m.dashboard_ssh_keys() }
				];
	});
</script>

<div class="scroll">
<header class="head">
	<p class="date">{date}</p>
	<h1 class="title">{data.session.organization?.name ?? m.dashboard_title()}</h1>
	<p class="version">{info.failed ? m.version_unavailable() : info.version && m.version_label({ version: info.version })}</p>
	<DashCounters {counters} />
</header>

{#if mcpError}<div class="banner"><Banner tone="alert">{m.mcp_connect_error({ error: mcpError })}</Banner></div>{/if}
{#if failingSinks.length}<div class="banner"><FailingBanner names={failingSinks} /></div>{/if}

<div class="grid">
	<SessionsCard {recent} />
	<TerminalsCard accessible={terminals} />
	{#if appList.state === 'error' || (appList.state === 'ok' && appList.value.length)}<AppsCard accessible={appList} />{/if}
	{#if manager}
		<HealthCard resources={res} />
		<PoolsCard {pools} />
		<EventsCard {events} />
	{:else}
		<KeysCard {keys} />
	{/if}
	<!-- the card shows once the caller has an oauth mcp resource (or its load failed), never as a loading placeholder -->
	{#if mcp.state === 'error' || (mcp.state === 'ok' && mcp.value.length)}<McpConnectionsCard connections={mcp} reload={loadMcp} />{/if}
</div>
</div>

<style>
	.scroll {
		padding: 32px 32px 48px;
	}
	.head {
		display: flex;
		flex-direction: column;
		align-items: center;
		max-width: 928px;
		margin: 0 auto;
	}
	.date {
		margin: 6px 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
	.title {
		margin: 0;
		font: var(--miso-font-ui-32-med);
		color: var(--miso-txt-primary);
	}
	.version {
		margin: var(--miso-sp-04) 0 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
	.banner {
		max-width: 928px;
		margin: 0 auto var(--miso-sp-24);
	}
	.grid {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(min(100%, 28rem), 1fr));
		gap: var(--miso-sp-24);
		max-width: 1600px;
		margin: 0 auto;
	}

	/* a phone leaves the cards the width for their rows and the link in their header */
	@media (max-width: 640px) {
		.scroll {
			padding: 24px 12px 32px;
		}
	}
</style>