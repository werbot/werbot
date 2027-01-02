<script lang="ts">
	import { onMount } from 'svelte';
	import type { Timestamp } from '@bufbuild/protobuf/wkt';
	import { Role } from '#lib/gen/werbot/v1/user_pb.js';
	import type { PageProps } from './$types';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { Avatar, Button, FilledField, Modal, SettingsCard, toast } from '#lib/ui/index.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import RoleLabel from '#lib/members/RoleLabel.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { members, profile } from '#lib/api.js';
	import { profileEmail } from '#lib/emailchange.js';
	import { failToast, refusal } from '#lib/errors.js';
	import { fmtDay } from '#lib/format.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let { data }: PageProps = $props();

	// as identity.validatePassword (12 to 256 characters)
	const MIN_PASSWORD = 12;

	let name = $state('');
	let savedName = $state('');
	let login = $state('');
	let createdAt = $state<Timestamp>();
	let email = $state('');
	let savedEmail = $state('');
	let emailPassword = $state('');
	// a new email that waits for the link mailed to it
	let pending = $state('');
	const emailChanged = $derived(email.trim().toLowerCase() !== savedEmail);
	const profileChanged = $derived(name.trim() !== savedName || emailChanged);
	let current = $state('');
	let next = $state('');
	// the last owner cannot delete the account: known up front instead of after the click
	let lastOwner = $state(false);
	let deleting = $state(false);
	// a save after a failed load would blank the name: LoadFailed replaces the forms
	let failed = $state(false);

	// A stale tab may hold an old email: re-read it so the password field shows.
	async function refreshSavedEmail() {
		try {
			savedEmail = (await profile.getProfile({})).user?.email ?? savedEmail;
		} catch {
			// keep savedEmail: the save error is already shown
		}
	}

	async function save(e: SubmitEvent) {
		e.preventDefault();
		try {
			const sent = emailChanged;
			const res = await profile.updateProfile({ name, email, currentPassword: sent ? emailPassword : '' });
			({ email: savedEmail, pending } = profileEmail(res));
			email = savedEmail;
			savedName = name = res.user?.name ?? name;
			emailPassword = '';
			toast({ tone: 'success', text: sent ? m.profile_email_sent({ email: pending }) : m.common_saved() });
		} catch (e) {
			failToast(refusal(e));
			if (ConnectError.from(e).code === Code.InvalidArgument) await refreshSavedEmail();
		}
	}

	async function cancelEmail() {
		try {
			await profile.cancelEmailChange({});
			pending = '';
			toast({ tone: 'success', text: m.profile_email_canceled() });
		} catch (e) {
			failToast(refusal(e));
		}
	}

	async function changePassword(e: SubmitEvent) {
		e.preventDefault();
		try {
			await profile.changePassword({ currentPassword: current, newPassword: next });
			toast({ tone: 'success', text: m.common_saved() });
			current = next = '';
		} catch (e) {
			failToast(refusal(e));
		}
	}

	async function load() {
		failed = false;
		try {
			const res = await profile.getProfile({});
			const user = res.user;
			name = savedName = user?.name ?? '';
			({ email: savedEmail, pending } = profileEmail(res));
			email = savedEmail;
			login = user?.login ?? '';
			createdAt = user?.createdAt;
		} catch (e) {
			failed = true;
			failToast(e);
		}
		if (data.session.role === Role.OWNER) {
			// a failed count leaves the button on: the server still refuses the last owner
			members.listMembers({}).then((r) => (lastOwner = r.members.filter((x) => x.role === Role.OWNER).length <= 1), () => {});
		}
	}

	onMount(load);

	async function requestDeletion() {
		deleting = false;
		try {
			await profile.requestAccountDeletion({});
			toast({ tone: 'success', text: m.profile_delete_sent() });
		} catch (e) {
			failToast(refusal(e));
		}
	}
</script>

<PageHeader title={m.profile_title()} />
<PageBody width={720}>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else}
		<SettingsCard>
			<form onsubmit={save}>
				<div class="me wb-me">
					<span class="me__avatar"><Avatar name={name || savedEmail} size={56} /></span>
					<div class="me__text">
						<span class="me__name">{savedName || login}</span>
						<span class="me__meta">
							<RoleLabel role={data.session.role} />
							<span>@{login}{#if createdAt}&ensp;·&ensp;{m.profile_member_since_day({ day: fmtDay(createdAt) })}{/if}</span>
						</span>
					</div>
				</div>
				<FieldRow even>
					<FilledField label={m.field_name()} bind:value={name} required autocomplete="name" />
					<FilledField type="email" label={m.field_email()} bind:value={email} required autocomplete="email" />
				</FieldRow>
				{#if pending}
					<div class="stack">
						<p class="muted">{m.profile_email_pending({ email: pending })}</p>
						<div><Button type="button" size={40} scheme="g" variant="plain" onclick={cancelEmail}>{m.profile_email_cancel()}</Button></div>
					</div>
				{/if}
				{#if emailChanged}
					<FieldRow even>
						<FormField type="password" label={m.profile_password_current()} hint={m.profile_email_password()} bind:value={emailPassword} required autocomplete="current-password" />
					</FieldRow>
				{/if}
				<div><Button size={40} type="submit" variant="solid" disabled={!profileChanged || (emailChanged && !emailPassword)}>{m.profile_save()}</Button></div>
			</form>
		</SettingsCard>

		<SettingsCard icon="lock" title={m.profile_password_title()}>
			<form onsubmit={changePassword}>
				<FieldRow even>
					<FilledField type="password" label={m.profile_password_current()} bind:value={current} required autocomplete="current-password" />
					<FormField
						type="password"
						label={m.profile_password_new()}
						hint={m.profile_password_hint({ min: MIN_PASSWORD })}
						bind:value={next}
						required
						minlength={MIN_PASSWORD}
						autocomplete="new-password"
					/>
				</FieldRow>
				<div><Button size={40} type="submit" variant="solid" disabled={!current || next.length < MIN_PASSWORD}>{m.profile_password_submit()}</Button></div>
			</form>
		</SettingsCard>

		<div class="danger">
			<SettingsCard icon="trash_can" title={m.profile_delete_title()}>
				<div class="stack">
					<p class="muted">{m.profile_delete_warning()}</p>
					<div class="row">
						<Button size={40} scheme="w" variant="solid" disabled={lastOwner} onclick={() => (deleting = true)}>{m.profile_delete_open()}</Button>
						{#if lastOwner}<span class="muted">{m.profile_delete_last_owner_hint()}</span>{/if}
					</div>
				</div>
			</SettingsCard>
		</div>
	{/if}
</PageBody>

<Modal bind:open={deleting} title={m.profile_delete_title()}>
	<p>{m.profile_delete_confirm_email({ email: savedEmail })}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (deleting = false)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={requestDeletion}>{m.profile_delete_submit()}</Button>
	{/snippet}
</Modal>

<style>
	form,
	.stack {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.me {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-16);
		margin-bottom: var(--miso-sp-08);
	}

	.me__text {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-04);
		min-width: 0;
	}

	.me__name {
		font: var(--miso-font-ui-16-semi);
		color: var(--miso-txt-accent);
	}

	.me__meta {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-08);
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	/* the context column shows the avatar and the name from 1024px up */
	@media (min-width: 1024px) {
		.me__avatar,
		.me__name {
			display: none;
		}
	}

	.row {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-12);
	}

	.muted {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	/* the danger zone: a red outline and a red title */
	.danger :global(.miso-settings-card) {
		box-shadow: inset 0 0 0 1px var(--miso-txt-alert);
	}

	.danger :global(.miso-settings-card__in),
	.danger :global(.miso-settings-card__icon) {
		color: var(--miso-txt-alert);
	}
</style>
