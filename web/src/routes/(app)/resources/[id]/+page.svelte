<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { page } from '$app/state';
	import { Badge, Banner, Button, InfoBlock, PropertyRow, Skeleton, Tabs } from '#lib/ui/index.js';
	import { gateways, resources } from '#lib/api.js';
	import { isConsole } from '#lib/apps/console.js';
	import { managesApps } from '#lib/apps/manage.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
	import type { OIDCClient } from '#lib/gen/werbot/v1/app_pb.js';
	import { Role } from '#lib/gen/werbot/v1/user_pb.js';
	import type { Resource, ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
	import { ConfigSchema as SshConfigSchema } from '#lib/gen/werbot/connector/ssh/v1/ssh_pb.js';
	import { ConfigSchema as McpConfigSchema } from '#lib/gen/werbot/connector/mcp/v1/mcp_pb.js';
	import { connectHints } from '#lib/resources/connectHints.js';
	import { warningLabel, warningTone } from '#lib/resources/kube.js';
	import { mcpLocalPort } from '#lib/resources/forms/index.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { activeTab } from '#lib/tabs.js';
	import { resourceTabs } from '#lib/resources/tabs.js';
	import HealthDot from '#lib/resources/HealthDot.svelte';
	import AccessTab from '#lib/resources/AccessTab.svelte';
	import CredentialsTab from '#lib/resources/CredentialsTab.svelte';
	import HostKeyTab from '#lib/resources/HostKeyTab.svelte';
	import RulesTab from '#lib/resources/RulesTab.svelte';
	import SettingsTab from '#lib/resources/SettingsTab.svelte';
	import LaunchHint from '#lib/resources/LaunchHint.svelte';
	import OidcClientCard from '#lib/resources/OidcClientCard.svelte';
	import SamlIdpCard from '#lib/resources/SamlIdpCard.svelte';
	import { firstPort, isBuiltinPreset, launchHint, presetOf } from '#lib/resources/presets.js';
	import { clientOnly } from '#lib/gateways/relay.js';
	import { hasTerminal, terminalHref } from '#lib/terminal/socket.js';
	import { m } from '#lib/paraglide/messages.js';

	let resource = $state<Resource>();
	let types = $state<ResourceType[]>([]);
	let pool = $state<Gateway>();
	let failed = $state(false);
	// the OIDC client of an application, loaded by its card
	let oidc = $state<OIDCClient | null>();
	const manager = $derived(managesApps(page.data.session?.role, page.data.support));
	// a cloud console: no gateway, so no health, and the SAML identity provider it trusts
	const cloud = $derived(isConsole(resource?.type));
	const tabOptions = $derived(resourceTabs(page.params.id ?? '', resource?.type));
	// tools is a page of its own: ?tab=tools here falls back to settings
	const tab = $derived(activeTab(page.url, tabOptions.filter((o) => o.value !== 'tools')));

	const preset = $derived(resource ? presetOf(types, resource) : undefined);
	const presetHint = $derived.by(() => {
		if (!preset?.launchHint || !resource) return '';
		const filled = launchHint(preset.launchHint, '127.0.0.1', firstPort(resource.configJson) || preset.defaultPorts[0]?.port || 0);
		return filled.replaceAll('<resource>', resource.name);
	});
	// a pool with no SSH address, only a WebSocket URL or the relay, has no ssh host to show
	const wsOnly = $derived(clientOnly(pool));

	// Connect hints by connector kinds: terminal or exec sessions, stream forwarding, datagram access.
	const hints = $derived.by(() => {
		const kinds = types.find((t) => t.name === resource?.type)?.kinds ?? [];
		// an ssh resource without port forwarding refuses every stream
		const ssh = resource?.config && anyIs(resource.config, SshConfigSchema) ? anyUnpack(resource.config, SshConfigSchema) : undefined;
		const out = connectHints({
			login: page.data.session?.user?.login ?? '',
			resource: resource?.name ?? '',
			type: resource?.type ?? '',
			kinds,
			stream: kinds.includes('stream') && (!ssh || ssh.portForwarding),
			wsOnly,
			support: page.data.support
		});
		if (resource?.type === 'mysql') {
			out.push(launchHint('mysql -h {host} -P {port} --ssl-mode=DISABLED', '127.0.0.1', 3306));
			out.push(launchHint('mariadb -h {host} -P {port} --skip-ssl', '127.0.0.1', 3306));
		}
		if (resource?.type === 'postgres') out.push(launchHint('psql "postgres://{host}:{port}/<db>?sslmode=disable"', '127.0.0.1', 5432));
		if (resource?.type === 'redis') out.push(launchHint('redis-cli -p {port}', '127.0.0.1', 6379));
		if (resource?.type === 'mongodb') out.push(launchHint('mongosh "mongodb://{host}:{port}/?directConnection=true"', '127.0.0.1', 27017));
		if (resource?.type === 'elasticsearch') out.push(launchHint('curl http://{host}:{port}/_cat/indices', '127.0.0.1', 9200));
		if (resource?.config && anyIs(resource.config, McpConfigSchema)) out.push(m.resources_mcp_hint({ port: mcpLocalPort(anyUnpack(resource.config, McpConfigSchema)!.url) }));
		return out;
	});

	async function load() {
		failed = false;
		try {
			[{ resource }, { types }] = await Promise.all([
				resources.getResource({ id: page.params.id }),
				resources.listResourceTypes({})
			]);
			// only the hints need the pool: a failed lookup keeps the default hints
			pool = (await gateways.listGateways({}).catch(() => undefined))?.gateways.find((g) => g.id === resource?.gatewayId);
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	onMount(load);
</script>

<PageHeader title={resource?.name ?? ''} breadcrumbs={[{ label: m.resources_title(), href: '/resources' }, { label: resource?.name ?? '' }]}>
	{#snippet toolbar()}
		{#if resource && !cloud}<HealthDot health={resource.health} />{/if}
		{#if preset}<Badge tone="accent">{m.resources_preset_badge({ name: preset.displayName || preset.name })}</Badge>{/if}
		{#if resource?.headerSsoUnverified}<Badge tone="alert">{m.resources_site_header_sso_unverified()}</Badge>{/if}
		{#if oidc && !oidc.pkce}<Badge tone="alert">{m.idp_oidc_pkce_off()}</Badge>{/if}
		{#if resource && hasTerminal(types, resource.type)}
			<Button scheme="g" variant="plain" size={40} onclick={() => goto(terminalHref(resource!.name))}>{m.terminal_open()}</Button>
		{/if}
	{/snippet}
	{#snippet tabs()}
		<Tabs options={tabOptions} value={tab} />
	{/snippet}
</PageHeader>
<PageBody width={960}>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !resource}
		<Skeleton variant="rect" height={240} />
	{:else if resource}
		{#if resource.health?.error}<Banner tone="alert">{m.resources_health_error({ error: resource.health.error })}</Banner>{/if}
		{#if resource.health?.version || resource.health?.warnings.length}
			<div class="checks">
				{#if resource.health.version}<PropertyRow label={m.resources_health_version()}>{resource.health.version}</PropertyRow>{/if}
				<!-- by index: a gateway may repeat a code -->
				{#each resource.health.warnings as code, i (i)}<Banner tone={warningTone(code)}>{warningLabel(code)}</Banner>{/each}
			</div>
		{/if}
		{#if hints.length || presetHint}
			<InfoBlock title={m.resources_connect_title()}>
				{#each hints as h (h)}<div><code>{h}</code></div>{/each}
				{#if preset && presetHint}
					<!-- only a built-in hint carries a script after "#" -->
					{#if isBuiltinPreset(preset)}
						<LaunchHint hint={presetHint} />
					{:else}
						<div>{m.resources_launch_hint()}: <code>{presetHint}</code></div>
					{/if}
				{/if}
			</InfoBlock>
		{/if}
		{#if tab === 'rules'}
			<!-- the rules tab is its own set of cards -->
			<RulesTab resourceId={resource.id} />
		{:else}
			<div class="card">
				{#if tab === 'settings'}
					<SettingsTab bind:resource {types} />
				{:else if tab === 'credentials'}
					<CredentialsTab bind:resource type={types.find((t) => t.name === resource?.type)} {preset} />
				{:else if tab === 'access'}
					<AccessTab {resource} />
				{:else if tab === 'host_key'}
					<HostKeyTab bind:resource />
				{/if}
			</div>
		{/if}
		{#if manager && resource.type === 'site'}
			<OidcClientCard resourceId={resource.id} visible={tab === 'settings'} bind:client={oidc} />
		{/if}
		{#if manager && cloud && tab === 'settings'}
			<SamlIdpCard owner={page.data.session?.role === Role.OWNER} />
		{/if}
	{/if}
</PageBody>

<style>
	.checks {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.card {
		background: var(--miso-cont-top);
		box-shadow: var(--miso-shadow-cont-minor-outline);
		border-radius: var(--miso-radius-08);
		padding: var(--miso-sp-16);
	}
</style>
