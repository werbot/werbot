<script lang="ts">
	import { page } from '$app/state';
	import { Badge, Button, Checkbox, FilledField, Modal, Segmented, type SelectOption } from '#lib/ui/index.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import LabelsEditor from '#lib/resources/LabelsEditor.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import FilledMultiSelect from '#lib/FilledMultiSelect.svelte';
	import type { PolicyDraft } from './policyDraft.js';

	interface Props {
		/** the form element id: the drawer footer submits it */
		id: string;
		draft: PolicyDraft;
		users: SelectOption[];
		teams: SelectOption[];
		resources: SelectOption[];
		durationError: string;
		/** the module approval rule of the saved policy; empty: the core rule */
		rule?: string;
		/** asks to reset the rule to the core rule */
		onresetrule?: () => void;
		onsubmit: () => void;
		/** the chat approval confirm is open: the drawer ignores Escape meanwhile */
		confirming?: boolean;
	}

	let { id, draft = $bindable(), users, teams, resources, durationError, rule = '', onresetrule, onsubmit, confirming = $bindable(false) }: Props = $props();

	// chat approval needs an edition with the chatops module
	const chatops = $derived(page.data.features.features.includes('chatops'));

	// turning chat approval on waits for the confirm; turning it off does not
	function chatClick(e: MouseEvent) {
		if (draft.chatApprove) return;
		e.preventDefault();
		confirming = true;
	}
</script>

<form
	{id}
	onsubmit={(e) => {
		e.preventDefault();
		onsubmit();
	}}
>
	<FilledField label={m.approvals_name()} bind:value={draft.name} required maxlength={63} />

	<fieldset>
		<legend>{m.approvals_resources()}</legend>
		<div>
			<Segmented
				size={32}
				options={[
					{ value: 'resources', label: m.approvals_by_resources() },
					{ value: 'labels', label: m.approvals_by_labels() }
				]}
				bind:value={draft.by}
			/>
		</div>
		{#if draft.by === 'resources'}
			<FilledMultiSelect label={m.approvals_add_resource()} options={resources} bind:value={draft.resourceIds} />
		{:else}
			<LabelsEditor bind:rows={draft.labels} />
		{/if}
	</fieldset>

	<fieldset>
		<legend>{m.approvals_requesters()}</legend>
		<div class="checks">
			<Checkbox bind:checked={draft.requesters.allUsers}>{m.approvals_all_users()}</Checkbox>
			<Checkbox bind:checked={draft.requesters.allAgents}>{m.approvals_all_agents()}</Checkbox>
		</div>
		{#if !draft.requesters.allUsers}
			<FilledMultiSelect label={m.approvals_add_user()} options={users} bind:value={draft.requesters.users} />
			<FilledMultiSelect label={m.approvals_add_team()} options={teams} bind:value={draft.requesters.teams} />
		{/if}
	</fieldset>

	<fieldset>
		<legend>{m.approvals_approvers()}</legend>
		<p class="hint">{m.approvals_approvers_hint()}</p>
		<FilledMultiSelect label={m.approvals_add_user()} options={users} bind:value={draft.approvers.users} />
		<FilledMultiSelect label={m.approvals_add_team()} options={teams} bind:value={draft.approvers.teams} />
	</fieldset>

	{#if rule}
		<fieldset>
			<legend>{m.approvals_rule()}</legend>
			<div><Badge tone="ghost">{rule}</Badge></div>
			<p class="hint">{m.approvals_rule_hint()}</p>
			<div><Button type="button" size={40} scheme="g" variant="plain" onclick={onresetrule}>{m.approvals_rule_reset()}</Button></div>
		</fieldset>
	{/if}

	<fieldset>
		<legend>{m.approvals_mode()}</legend>
		<div>
			<Segmented
				size={32}
				options={[
					{ value: 'manual', label: m.approvals_mode_manual() },
					{ value: 'auto', label: m.approvals_mode_auto() }
				]}
				bind:value={draft.mode}
			/>
		</div>
		<!-- a policy has a module rule or a condition, never both -->
		{#if draft.mode === 'manual' && !rule}
			<FormField label={m.approvals_auto_condition()} placeholder="context.risk < 30" hint={m.approvals_auto_condition_hint()} maxlength={1024} bind:value={draft.autoCondition} />
		{/if}
		<FieldRow even>
			<FormField
				label={m.approvals_max_duration()}
				placeholder="8h"
				hint={m.approvals_max_duration_hint()}
				error={durationError}
				bind:value={draft.maxDuration}
			/>
		</FieldRow>
		<div class="checks">
			<Checkbox bind:checked={draft.requireReason}>{m.approvals_require_reason()}</Checkbox>
			<Checkbox bind:checked={draft.fourEyes}>{m.approvals_four_eyes()}</Checkbox>
			<Checkbox bind:checked={draft.breakGlass}>{m.approvals_break_glass()}</Checkbox>
			{#if chatops}
				<Checkbox bind:checked={draft.chatApprove} onclick={chatClick}>{m.approvals_chat_approve()}</Checkbox>
				<p class="hint">{m.approvals_chat_approve_hint()}</p>
			{/if}
		</div>
	</fieldset>
</form>

<Modal open={confirming} onclose={() => (confirming = false)} title={m.approvals_chat_approve_confirm_title()}>
	<p>{m.approvals_chat_approve_confirm_body()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (confirming = false)}>{m.common_cancel()}</Button>
		<Button size={40} variant="solid" onclick={() => ((draft.chatApprove = true), (confirming = false))}>{m.approvals_chat_approve_confirm_ok()}</Button>
	{/snippet}
</Modal>

<style>
	form,
	fieldset {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	form {
		gap: var(--miso-sp-24);
	}

	fieldset {
		margin: 0;
		padding: 0;
		border: 0;
		min-width: 0;
	}

	legend {
		padding: 0;
		font: var(--miso-font-ui-13-semi);
		color: var(--miso-txt-primary);
	}

	.checks {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
