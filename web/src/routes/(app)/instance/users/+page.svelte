<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { goto } from '$app/navigation';
	import { Button, Modal, SettingsCard, toast } from '#lib/ui/index.js';
	import { instance } from '#lib/api.js';
	import { failToast, refusal, serverText } from '#lib/errors.js';
	import FormField from '#lib/FormField.svelte';
	import AdminsCard from '#lib/instance/AdminsCard.svelte';
	import { InstanceAdmins } from '#lib/instance/admins.svelte.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let email = $state('');
	// the address the confirmation names; the form may change behind the dialog
	let confirming = $state('');
	const admins = new InstanceAdmins();

	onMount(admins.load);

	function ask(e: SubmitEvent) {
		e.preventDefault();
		confirming = email.trim();
	}

	// the server refuses the sole owner of an organization and the last instance admin, and names which
	async function remove() {
		const target = confirming;
		confirming = '';
		try {
			await instance.deleteUser({ email: target });
			toast({ tone: 'success', text: m.instance_users_deleted() });
			email = '';
			// the own account takes the session with it; any other may have been an admin's
			if (target.toLowerCase() === page.data.session.user?.email.toLowerCase()) await goto('/login');
			else await admins.load();
		} catch (err) {
			failToast(refusal(serverText(err)));
		}
	}
</script>

<PageHeader title={m.instance_users_title()} />
<PageBody width={720}>
	<AdminsCard model={admins} me={page.data.session.user?.id ?? ''} />
	<SettingsCard icon="person_remove" title={m.instance_users_delete()}>
		<form onsubmit={ask}>
			<p class="hint">{m.instance_users_hint()}</p>
			<FormField type="email" label={m.field_email()} maxlength={254} bind:value={email} required />
			<div><Button size={40} type="submit" scheme="w" variant="solid" disabled={!email.trim()}>{m.instance_users_delete()}</Button></div>
		</form>
	</SettingsCard>
</PageBody>

<Modal open={confirming !== ''} onclose={() => (confirming = '')} title={m.instance_users_delete()}>
	<p>{m.instance_users_confirm({ email: confirming })}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (confirming = '')}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{m.instance_users_delete()}</Button>
	{/snippet}
</Modal>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}
</style>
