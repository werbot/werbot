<script lang="ts">
	import { onMount } from 'svelte';
	import { Button, Modal, Table, toast, type SelectOption } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import { access, members, teams } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import FrozenNote from '#lib/orgdata/FrozenNote.svelte';
	import { userOptions } from '#lib/members/options.js';
	import type { Binding } from '#lib/gen/werbot/v1/access_pb.js';
	import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FormField from '#lib/FormField.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import CheckAccess from './CheckAccess.svelte';
	import LabelChips from './LabelChips.svelte';
	import { formatPorts, parsePorts } from './forms/ports.js';

	let { resource }: { resource: Resource } = $props();

	let bindings = $state<Binding[]>([]);
	let users = $state<SelectOption[]>([]);
	let teamOptions = $state<SelectOption[]>([]);
	// avatars are keyed by login
	let logins = $state(new Map<string, string>());
	let failed = $state(false);
	let selectorError = $state('');
	let portsError = $state('');
	let subjectType = $state('user');
	let subjectId = $state('');
	let target = $state('resource');
	let selector = $state('');
	let ports = $state('');
	let menuOpen = $state('');
	let removing = $state<Binding | null>(null);

	// ports only limit stream and datagram sessions, which only tcp and udp resources open
	const withPorts = $derived(resource.type === 'tcp' || resource.type === 'udp');
	const subjects = $derived(subjectType === 'user' ? users : teamOptions);
	const names = $derived(new Map([...users, ...teamOptions].map((o) => [o.value, o.label])));
	const targets = $derived([
		{ value: 'resource', label: m.access_this_resource() },
		{ value: 'selector', label: m.access_selector() }
	]);
	// ListBindings also returns every selector binding; show only those matching this resource.
	const visible = $derived(
		bindings.filter((b) => b.resourceId || Object.entries(b.labelSelector).every(([k, v]) => resource.labels[k] === v))
	);

	async function refresh() {
		({ bindings } = await access.listBindings({ resourceId: resource.id }));
	}

	async function load() {
		failed = false;
		try {
			const [, mem, tm] = await Promise.all([refresh(), members.listMembers({}), teams.listTeams({})]);
			users = userOptions(mem.members);
			logins = new Map(mem.members.flatMap((x) => (x.user ? [[x.user.id, x.user.login]] : [])));
			teamOptions = tm.teams.map((t) => ({ value: t.id, label: t.name }));
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	onMount(load);

	async function run(action: () => Promise<unknown>) {
		try {
			await action();
			await refresh();
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(e);
		}
	}

	function remove() {
		const b = removing;
		removing = null;
		if (b) run(() => access.deleteBinding({ id: b.id }));
	}

	function add(e: SubmitEvent) {
		e.preventDefault();
		selectorError = portsError = '';
		const [key, ...rest] = selector.split('=');
		if (target === 'selector' && (!key || rest.length === 0)) {
			selectorError = m.access_selector_invalid();
			return;
		}
		let portRanges;
		try {
			portRanges = withPorts ? parsePorts(ports) : [];
		} catch {
			portsError = m.resources_ports_invalid();
			return;
		}
		return run(() =>
			access.createBinding({
				subjectType,
				subjectId,
				ports: portRanges,
				...(target === 'resource' ? { resourceId: resource.id } : { labelSelector: { [key]: rest.join('=') } })
			})
		);
	}
</script>

{#if failed}
	<LoadFailed onretry={load} />
{:else}
	<h3>{m.access_bindings()}</h3>
	{#if visible.length === 0}
		<p>{m.access_none()}</p>
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.access_subject()}</th>
				<th>{m.access_target()}</th>
				{#if withPorts}<th>{m.access_col_ports()}</th>{/if}
				<th></th>
			{/snippet}
			{#each visible as b (b.id)}
				{@const name = names.get(b.subjectId) ?? b.subjectId}
				{@const user = b.subjectType === 'user'}
				<tr>
					<td>
						<CellLead icon={user ? 'person' : 'people'} avatar={user ? logins.get(b.subjectId) : undefined}>
							{name}
							{#snippet sub()}{user ? m.access_user() : m.access_team()}{/snippet}
						</CellLead>
					</td>
					<td>{#if b.resourceId}{m.access_this_resource()}{:else}<LabelChips labels={b.labelSelector} />{/if}</td>
					{#if withPorts}<td>{formatPorts(b.ports) || m.access_all_ports()}</td>{/if}
					<td class="more">
						<RowMenu label={m.access_remove()} onselect={() => (removing = b)} bind:open={() => menuOpen === b.id, (v) => (menuOpen = v ? b.id : '')} />
					</td>
				</tr>
			{/each}
		</Table>
	{/if}

	<form onsubmit={add}>
		<FilledSelect
			label={m.access_subject_type()}
			options={[{ value: 'user', label: m.access_user() }, { value: 'team', label: m.access_team() }]}
			bind:value={subjectType}
			onchange={() => (subjectId = '')}
		/>
		<FilledSelect label={m.access_subject()} options={subjects} bind:value={subjectId} />
		<FilledSelect label={m.access_target()} options={targets} bind:value={target} onchange={() => (selectorError = portsError = '')} />
		{#if target === 'selector'}<FormField label={m.access_selector()} bind:value={selector} placeholder="env=prod" error={selectorError} />{/if}
		{#if withPorts}<FormField label={m.access_ports()} bind:value={ports} placeholder="22, 8000-8100" hint={m.access_ports_hint()} error={portsError} />{/if}
		<div><Button size={40} type="submit" variant="solid" disabled={!subjectId}>{m.access_add()}</Button></div>
	</form>

	<CheckAccess resourceId={resource.id} {users} {withPorts} />
{/if}

<Modal open={removing !== null} onclose={() => (removing = null)} title={m.access_remove()}>
	<p>{m.access_remove_confirm()}</p>
	<FrozenNote />
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (removing = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{m.access_remove()}</Button>
	{/snippet}
</Modal>

<style>
	.more {
		text-align: right;
	}

	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		max-width: 480px;
		margin-block: 16px;
	}
</style>
