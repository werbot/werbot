<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Badge, Button, EmptyState, Modal, Skeleton, Table, Tabs, toast } from '#lib/ui/index.js';
	import { mcpTools, members, resources } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { MCPToolPin } from '#lib/gen/werbot/v1/mcp_pb.js';
	import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
	import type { SelectOption } from '#lib/ui/index.js';
	import { userOptions } from '#lib/members/options.js';
	import { m } from '#lib/paraglide/messages.js';
	import Ago from '#lib/Ago.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import FrozenNote from '#lib/orgdata/FrozenNote.svelte';
	import { frozenNote } from '#lib/orgdata/lifecycle.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import ToolRules from '#lib/mcp/ToolRules.svelte';
	import { resourceTabs } from '#lib/resources/tabs.js';

	let resource = $state<Resource>();
	let pins = $state<MCPToolPin[]>([]);
	let users = $state<SelectOption[]>([]);
	let failed = $state(false);
	let busy = $state('');
	// the tool whose block is asked about first, as a frozen plan lets no blocked tool be approved again
	let blocking = $state<MCPToolPin>();
	// tools whose row shows the description and the input schema
	let open = $state<string[]>([]);

	const id = $derived(page.params.id ?? '');
	const who = (uid: string) => users.find((u) => u.value === uid)?.label ?? uid;

	async function load() {
		failed = false;
		try {
			const [r, p, mem] = await Promise.all([resources.getResource({ id }), mcpTools.listPins({ resourceId: id }), members.listMembers({})]);
			[resource, pins, users] = [r.resource, p.pins, userOptions(mem.members)];
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	// Approve sends the hash of the version shown: a tool changed since then is refused and the reload shows the new one.
	// A missing fresh MFA opens the step-up dialog (the transport interceptor).
	async function decide(pin: MCPToolPin, approve: boolean) {
		busy = pin.tool;
		try {
			if (approve) await mcpTools.approvePin({ resourceId: id, tool: pin.tool, hash: pin.hash });
			else await mcpTools.blockPin({ resourceId: id, tool: pin.tool });
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(e);
		}
		busy = '';
		pins = (await mcpTools.listPins({ resourceId: id }).catch(() => ({ pins }))).pins;
	}

	function block(pin: MCPToolPin) {
		if (frozenNote(page.data.features?.planState)) blocking = pin;
		else decide(pin, false);
	}

	function confirmBlock() {
		const pin = blocking;
		blocking = undefined;
		if (pin) decide(pin, false);
	}

	// the stored schema is compact JSON; anything that does not parse shows as stored
	function pretty(json: string): string {
		try {
			return JSON.stringify(JSON.parse(json), null, 2);
		} catch {
			return json;
		}
	}

	const toggle = (tool: string) => (open = open.includes(tool) ? open.filter((t) => t !== tool) : [...open, tool]);

	onMount(load);
</script>

<!-- the header of the resource page: its tabs, tools active -->
<PageHeader title={resource?.name ?? ''} breadcrumbs={[{ label: m.resources_title(), href: '/resources' }, { label: resource?.name ?? '' }]}>
	{#snippet tabs()}
		<Tabs options={resourceTabs(id, 'mcp')} value="tools" />
	{/snippet}
</PageHeader>
<PageBody width={960}>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !resource}
		<Skeleton variant="rect" height={240} />
	{:else}
		<section class="card">
			{#if pins.length === 0}
				<EmptyState icon="powerplug" title={m.mcp_tools_empty()} />
			{:else}
				<Table>
					{#snippet header()}
						<th>{m.mcp_tools_tool()}</th>
						<th>{m.mcp_tools_status()}</th>
						<th>{m.mcp_tools_first_seen()}</th>
						<th>{m.mcp_tools_changed_at()}</th>
						<th>{m.mcp_tools_decided_by()}</th>
						<th></th>
					{/snippet}
					{#each pins as p (p.tool)}
						<tr>
							<!-- tool names are ^[A-Za-z0-9_.-]{1,128}$, shown as text -->
							<td class="wrap"><button class="tool" aria-expanded={open.includes(p.tool)} onclick={() => toggle(p.tool)}>{p.tool}</button></td>
							<td>
								<Badge tone={p.status === 'approved' ? 'accent' : 'alert'}>
									{p.status === 'approved' ? m.mcp_tools_status_approved() : p.status === 'blocked' ? m.mcp_tools_status_blocked() : p.status}
								</Badge>
							</td>
							<td class="muted"><Ago ts={p.firstSeenAt} /></td>
							<td class="muted">{#if p.changedAt}<Ago ts={p.changedAt} />{:else}—{/if}</td>
							<td class="muted">{p.decidedBy ? who(p.decidedBy) : '—'}</td>
							<td class="actions">
								{#if p.status === 'approved'}
									<Button size={40} scheme="w" variant="plain" disabled={busy === p.tool} onclick={() => block(p)}>{m.mcp_tools_block()}</Button>
								{:else}
									<Button size={40} variant="solid" disabled={busy === p.tool} onclick={() => decide(p, true)}>{m.mcp_tools_approve()}</Button>
								{/if}
							</td>
						</tr>
						{#if open.includes(p.tool)}
							<tr>
								<td colspan="6" class="details">
									{#if p.description}<p>{p.description}</p>{/if}
									<pre>{pretty(p.inputSchemaJson)}</pre>
								</td>
							</tr>
						{/if}
					{/each}
				</Table>
			{/if}
		</section>
		<ToolRules {resource} {users} />
	{/if}
</PageBody>

<Modal open={!!blocking} onclose={() => (blocking = undefined)} title={m.mcp_tools_block()}>
	<p>{m.mcp_tools_block_confirm({ tool: blocking?.tool ?? '' })}</p>
	<FrozenNote />
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (blocking = undefined)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={confirmBlock}>{m.mcp_tools_block()}</Button>
	{/snippet}
</Modal>

<style>
	.card {
		background: var(--miso-cont-top);
		box-shadow: var(--miso-shadow-cont-minor-outline);
		border-radius: var(--miso-radius-08);
		padding: var(--miso-sp-16);
		margin-bottom: var(--miso-sp-24);
	}
	.tool {
		padding: 0;
		border: 0;
		background: none;
		font-family: var(--miso-font-mono);
		color: var(--miso-txt-primary);
		cursor: pointer;
	}
	.tool:focus-visible {
		outline: 2px solid var(--wb-focus);
	}
	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}
	.actions {
		text-align: right;
	}
	.details p {
		margin: 0 0 var(--miso-sp-08);
		color: var(--miso-txt-secondary);
	}
	.details pre {
		margin: 0;
		padding: var(--miso-sp-12);
		max-height: 320px;
		overflow: auto;
		border-radius: var(--miso-radius-08);
		background: var(--miso-cont-low);
		font-family: var(--miso-font-mono);
		white-space: pre-wrap;
		word-break: break-all;
	}
</style>
