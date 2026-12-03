<script lang="ts">
	import { onMount } from 'svelte';
	import { Button, Modal, Table, toast, type SelectOption } from '#lib/ui/index.js';
	import { policy, teams } from '#lib/api.js';
	import { failToast, serverText } from '#lib/errors.js';
	import type { CustomPolicy } from '#lib/gen/werbot/v1/policy_pb.js';
	import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import { nextRuleName, ownRules, toolRuleCedar, type ToolRule } from './rule.js';

	/** Glob rules on the tools of an mcp resource, kept as custom policies mcp-<resource>-<n>. */
	let { resource, users }: { resource: Resource; users: SelectOption[] } = $props();

	let all = $state<CustomPolicy[]>([]);
	let teamOptions = $state<SelectOption[]>([]);
	let removing = $state<CustomPolicy | null>(null);
	let kind = $state<ToolRule['subject']['kind']>('all_users');
	let subjectId = $state('');
	let glob = $state('');
	let globError = $state('');
	let effect = $state<ToolRule['effect']>('deny');

	const rules = $derived(ownRules(all, resource.id));

	// a user or team rule names one; allow_agents always covers every agent
	const needsId = $derived(effect !== 'allow_agents' && (kind === 'user' || kind === 'team'));

	const kinds = [
		{ value: 'all_users', label: m.policies_commands_all_users() },
		{ value: 'user', label: m.access_user() },
		{ value: 'team', label: m.access_team() },
		{ value: 'all_agents', label: m.policies_commands_all_agents() }
	];
	const effects = [
		{ value: 'deny', label: m.mcp_rules_effect_deny() },
		{ value: 'approval', label: m.mcp_rules_effect_approval() },
		{ value: 'allow_agents', label: m.mcp_rules_effect_allow_agents() }
	];

	const refresh = async () => (all = (await policy.listCustomPolicies({})).policies);

	async function add(e: SubmitEvent) {
		e.preventDefault();
		let cedar: string;
		try {
			cedar = toolRuleCedar({ resourceId: resource.id, subject: { kind, id: subjectId }, toolGlob: glob, effect });
		} catch {
			globError = m.mcp_rules_glob_invalid();
			return;
		}
		try {
			await policy.createCustomPolicy({ name: nextRuleName(resource.name, all.map((p) => p.name)), cedar, enabled: true });
			toast({ tone: 'success', text: m.common_saved() });
			glob = '';
		} catch (err) {
			failToast(serverText(err));
		}
		await refresh().catch(failToast);
	}

	async function remove() {
		const p = removing;
		removing = null;
		if (!p) return;
		try {
			await policy.deleteCustomPolicy({ id: p.id });
			toast({ tone: 'success', text: m.common_deleted() });
		} catch (err) {
			failToast(err);
		}
		await refresh().catch(failToast);
	}

	onMount(() => {
		refresh().catch(failToast);
		teams.listTeams({}).then((r) => (teamOptions = r.teams.map((t) => ({ value: t.id, label: t.name }))), failToast);
	});
</script>

<section class="card">
	<h2>{m.mcp_rules_title()}</h2>
	{#if rules.length}
		<Table>
			{#each rules as p (p.id)}
				<tr>
					<td class="name">{p.name}</td>
					<td><pre>{p.cedar}</pre></td>
					<td class="actions">
						<Button size={40} scheme="w" variant="plain" icon="trash" aria-label={`${m.policies_custom_delete()}: ${p.name}`} onclick={() => (removing = p)} />
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
	<form onsubmit={add}>
		<FieldRow even>
			<FilledSelect label={m.mcp_rules_effect()} options={effects} bind:value={effect} />
			{#if effect !== 'allow_agents'}
				<FilledSelect label={m.mcp_rules_subject()} options={kinds} bind:value={kind} onchange={() => (subjectId = '')} />
			{/if}
		</FieldRow>
		{#if needsId}
			<FilledSelect label={kind === 'user' ? m.access_user() : m.access_team()} options={kind === 'user' ? users : teamOptions} bind:value={subjectId} />
		{/if}
		<FormField label={m.mcp_rules_tool()} bind:value={glob} oninput={() => (globError = '')} error={globError} placeholder="delete_*" maxlength={128} required spellcheck="false" />
		<p class="hint">{m.mcp_rules_hint()} <a href="/policies/custom">{m.policies_custom_title()}</a></p>
		<div><Button size={40} type="submit" variant="solid" iconLeft="plus" disabled={needsId && !subjectId}>{m.mcp_rules_add()}</Button></div>
	</form>
</section>

<Modal open={removing !== null} onclose={() => (removing = null)} title={m.policies_custom_delete()}>
	<p>{m.policies_custom_delete_confirm()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (removing = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{m.policies_custom_delete()}</Button>
	{/snippet}
</Modal>

<style>
	.card {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-16);
		background: var(--miso-cont-top);
		box-shadow: var(--miso-shadow-cont-minor-outline);
		border-radius: var(--miso-radius-08);
		padding: var(--miso-sp-16);
	}
	h2 {
		margin: 0;
		font: var(--miso-font-ui-18-semi);
		color: var(--miso-txt-primary);
	}
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		max-width: 560px;
	}
	.name {
		white-space: nowrap;
	}
	pre {
		margin: 0;
		font-family: var(--miso-font-mono);
		font-size: 12px;
		white-space: pre-wrap;
		word-break: break-all;
		color: var(--miso-txt-secondary);
	}
	.actions {
		text-align: right;
	}
	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
