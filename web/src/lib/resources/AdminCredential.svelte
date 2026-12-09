<script lang="ts">
	import { untrack } from 'svelte';
	import { Badge, Banner, Button, FilledField } from '#lib/ui/index.js';
	import { resources } from '#lib/api.js';
	import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { ADMIN_SLOT, ADMIN_USERNAME_PATTERN } from './adminCredential.js';
	import CredentialRef from './CredentialRef.svelte';
	import CredentialSection from './CredentialSection.svelte';
	import { refError } from './credentialRef.js';

	interface Props {
		resource: Resource;
		/** runs a credential change, reloads the resource; false when it failed (already toasted, through fail when given) */
		run: (action: () => Promise<unknown>, fail?: (e: unknown) => unknown) => Promise<boolean>;
	}

	let { resource, run }: Props = $props();

	// the stored name: a new password alone keeps it
	let username = $state(untrack(() => resource.adminUsername));
	let value = $state('');
	let mode = $state('value');
	let ref = $state('');

	async function save(e: SubmitEvent) {
		e.preventDefault();
		const base = { resourceId: resource.id, kind: 'password', slot: ADMIN_SLOT, username: username.trim() };
		const done =
			mode === 'ref'
				? await run(() => resources.setCredential({ ...base, ref: ref.trim() }), refError)
				: await run(() => resources.setCredential({ ...base, value: new TextEncoder().encode(value) }));
		if (done) value = ref = '';
	}
</script>

<CredentialSection id="admin-credential" title={m.resources_admin_credential_title()}>
	{#snippet status()}
		<Badge tone={resource.adminCredentialKind ? 'accent' : 'ghost'}>
			{resource.adminCredentialKind ? m.cred_set_password() : m.cred_not_set()}
		</Badge>
		{#if resource.adminUsername}<span class="user">{resource.adminUsername}</span>{/if}
	{/snippet}
	<Banner tone="info">{m.resources_admin_credential_hint()}</Banner>
	<form onsubmit={save}>
		<FilledField
			label={m.resources_admin_username()}
			bind:value={username}
			required
			maxlength={128}
			pattern={ADMIN_USERNAME_PATTERN}
			autocomplete="off"
			spellcheck="false"
		/>
		<CredentialRef bind:mode bind:ref allowed current={resource.adminCredentialRef}>
			<FilledField type="password" label={m.cred_kind_password()} bind:value autocomplete="new-password" required />
		</CredentialRef>
		<div class="wb-actions">
			<Button size={40} type="submit" variant="solid">{m.cred_save()}</Button>
			<Button
				size={40}
				type="button"
				scheme="w"
				variant="plain"
				disabled={!resource.adminCredentialKind}
				onclick={() => run(() => resources.clearCredential({ resourceId: resource.id, slot: ADMIN_SLOT }))}
			>
				{m.cred_clear()}
			</Button>
		</div>
	</form>
</CredentialSection>

<style>
	.user {
		color: var(--miso-txt-secondary);
		font: var(--miso-font-ui-12-reg);
		font-family: var(--miso-font-mono);
		overflow-wrap: anywhere;
	}
</style>
