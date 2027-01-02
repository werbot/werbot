<script lang="ts">
	import { Banner, Button, Checkbox, Modal, type SelectOption } from '#lib/ui/index.js';
	import { failToast } from '#lib/errors.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import { Role } from '#lib/gen/werbot/v1/user_pb.js';
	import type { SupportAccessRequest } from '#lib/gen/werbot/v1/support_access_pb.js';
	import { RequestDraft } from '#lib/supportaccess/form.svelte.js';
	import { requestable, type MyRequests } from '#lib/supportaccess/mine.svelte.js';
	import './tall-window.css';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		model: MyRequests;
		open: boolean;
		/** the request that the server made */
		onsent: (request: SupportAccessRequest) => void;
	}

	let { model, open = $bindable(), onsent }: Props = $props();

	const roles: SelectOption[] = [
		{ value: String(Role.MEMBER), label: m.role_member() },
		{ value: String(Role.ADMIN), label: m.role_admin() }
	];
	const draft = new RequestDraft();

	let organizations = $state.raw<SelectOption[]>();

	// the organizations are read each time the form opens
	$effect(() => {
		if (!open) return;
		draft.calm();
		organizations = undefined;
		requestable().then((o) => (organizations = o), failToast);
	});

	async function submit(e: SubmitEvent) {
		e.preventDefault();
		const made = await draft.submit(model.send);
		if (!made) return;
		open = false;
		onsent(made);
	}
</script>

<Modal bind:open title={m.support_access_request_title()} width={480}>
	<form id="support-request" class="tall-window" onsubmit={submit}>
		<p class="hint">{m.support_access_needs()} <a href="/profile/mfa">{m.support_access_mfa_link()}</a></p>
		<FilledSelect label={m.support_access_organization()} options={organizations ?? []} bind:value={draft.orgId} onchange={draft.calm} />
		<!-- names are not unique and can look alike: the id says which organization is chosen -->
		{#if draft.orgId}<p class="hint">{m.support_access_org_id({ id: draft.orgId })}</p>{/if}
		{#if organizations?.length === 0}<p class="hint">{m.support_access_no_organizations()}</p>{/if}
		<FormField
			multiline
			rows={2}
			label={m.requests_reason()}
			hint={m.support_access_reason_hint()}
			error={draft.short ? m.support_access_reason_short() : ''}
			maxlength={1000}
			bind:value={draft.reason}
			oninput={() => (draft.short = false)}
			required
		/>
		<FormField label={m.support_access_ticket()} maxlength={256} bind:value={draft.ticket} />
		<FieldRow even>
			<FilledSelect label={m.members_role()} options={roles} bind:value={draft.role} />
			<FilledSelect label={m.requests_duration()} options={draft.durations} bind:value={draft.duration} />
		</FieldRow>
		<Checkbox bind:checked={draft.emergency} onchange={draft.cap}>{m.support_access_emergency()}</Checkbox>
		{#if draft.emergency}<Banner tone="warning">{m.support_access_emergency_hint()}</Banner>{/if}
	</form>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (open = false)}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="support-request" variant="solid" disabled={model.busy || !draft.orgId}>
			{draft.emergency ? m.support_access_start_emergency() : m.support_access_request_submit()}
		</Button>
	{/snippet}
</Modal>

<style>
	/* a small gap: all of the form is in view, with its warning, also at 1280x720 */
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	.hint a {
		color: var(--miso-txt-link);
	}

	/* a phone: the long name of the button stays beside Cancel, a second line of the footer would make the form scroll */
	@media (max-width: 640px) {
		:global(.miso-modal:has(#support-request) .miso-modal__buttons) {
			gap: 8px;
			padding-inline: 12px;
		}
	}
</style>
