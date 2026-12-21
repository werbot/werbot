<script lang="ts">
	import { Button, FilledField, Modal } from '#lib/ui/index.js';
	import { organizations } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { openOrganization } from './switch.js';
	import { m } from '#lib/paraglide/messages.js';

	let { onclose }: { onclose: () => void } = $props();

	let name = $state('');
	let busy = $state(false);

	// the caller owns the new organization; the browser opens it at once
	async function submit(e: SubmitEvent) {
		e.preventDefault();
		busy = true;
		try {
			const { organization } = await organizations.createOrganization({ name: name.trim() });
			onclose();
			if (organization) await openOrganization({ id: organization.id, name: organization.name, ssoMethods: [] });
		} catch (err) {
			failToast(err);
		}
		busy = false;
	}
</script>

<Modal open {onclose} title={m.org_create()} width={420}>
	<form id="org-create" onsubmit={submit}>
		<FilledField label={m.org_create_name()} bind:value={name} required maxlength={128} autocomplete="off" />
	</form>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={onclose}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="org-create" variant="solid" disabled={busy}>{m.org_create()}</Button>
	{/snippet}
</Modal>
