<script lang="ts">
	import { Badge, Banner, Button, FilledField } from '#lib/ui/index.js';
	import { resources } from '#lib/api.js';
	import type { Resource, ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import { AGENT_SLOT, agentKinds, agentRole, agentStatus } from './agentCredential.js';
	import CredentialRef from './CredentialRef.svelte';
	import { refError } from './credentialRef.js';

	interface Props {
		resource: Resource;
		type: ResourceType;
		/** runs a credential change, reloads the resource; false when it failed (already toasted, through fail when given) */
		run: (action: () => Promise<unknown>, fail?: (e: unknown) => unknown) => Promise<boolean>;
	}

	let { resource, type, run }: Props = $props();

	let value = $state('');
	let mode = $state('value');
	let ref = $state('');
	const status = $derived(agentStatus(resource.agentReadonlyStatus));

	const kinds = $derived(agentKinds(type.credentialKinds));
	let picked = $state('');
	const kind = $derived(picked || kinds[0] || 'password');
	const kindText = (k: string) => (k === 'api_key' ? m.cred_kind_api_key() : m.cred_kind_password());

	async function save(e: SubmitEvent) {
		e.preventDefault();
		// the agent kinds (password, api_key) may all be references
		const done =
			mode === 'ref'
				? await run(() => resources.setCredential({ resourceId: resource.id, kind, ref: ref.trim(), slot: AGENT_SLOT }), refError)
				: await run(() => resources.setCredential({ resourceId: resource.id, kind, value: new TextEncoder().encode(value), slot: AGENT_SLOT }));
		if (done) value = ref = '';
	}
</script>

<section aria-labelledby="agent-credential">
	<h3 id="agent-credential">{m.resources_agent_credential()}</h3>
	<p class="status">
		<Badge tone={status.tone}>{status.text}</Badge>
		{#if resource.agentReadonlyDetail}<span class="detail">{resource.agentReadonlyDetail}</span>{/if}
	</p>
	<Banner tone="info">
		<span>{m.resources_agent_readonly_hint()}</span>
		<pre>{agentRole(type.name)}</pre>
	</Banner>
	<form onsubmit={save}>
		{#if kinds.length > 1}
			<FilledSelect
				label={m.cred_kind()}
				options={kinds.map((k) => ({ value: k, label: kindText(k) }))}
				value={kind}
				onchange={(v) => (picked = v)}
			/>
		{/if}
		<CredentialRef bind:mode bind:ref allowed current={resource.agentCredentialRef}>
			<FilledField type="password" label={kindText(kind)} bind:value autocomplete="new-password" required />
		</CredentialRef>
		<div class="wb-actions">
			<Button size={40} type="submit" variant="solid">{m.cred_save()}</Button>
			<Button
				size={40}
				type="button"
				scheme="w"
				variant="plain"
				disabled={!resource.agentCredentialKind}
				onclick={() => run(() => resources.clearCredential({ resourceId: resource.id, slot: AGENT_SLOT }))}
			>
				{m.cred_clear()}
			</Button>
		</div>
	</form>
</section>

<style>
	section,
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		max-width: 480px;
	}

	section {
		margin-top: var(--miso-sp-24);
	}

	h3 {
		margin: 0;
		font: var(--miso-font-ui-14-semi);
	}

	.status {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-08);
		margin: 0;
	}

	.detail {
		color: var(--miso-txt-secondary);
		font: var(--miso-font-ui-12-reg);
		overflow-wrap: anywhere;
	}

	pre {
		margin: var(--miso-sp-08) 0 0;
		font: var(--miso-font-ui-12-reg);
		font-family: var(--miso-font-mono);
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
</style>
