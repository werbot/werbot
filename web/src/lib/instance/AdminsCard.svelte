<script lang="ts">
	import { Badge, Button, Modal, PropertyRow, SettingsCard, Skeleton } from '#lib/ui/index.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { InstanceAdmins } from '#lib/instance/admins.svelte.js';
	import { m } from '#lib/paraglide/messages.js';

	const DOCS = 'https://docs.werbot.com/organizations/#make-a-user-an-instance-admin';

	// me: the caller's id
	let { model, me }: { model: InstanceAdmins; me: string } = $props();
</script>

<SettingsCard icon="shield" title={m.instance_admins_title()}>
	<p class="hint">{m.instance_admins_given()} <a href={DOCS} target="_blank" rel="noopener noreferrer">{m.instance_admins_docs()}</a></p>
	{#if model.failed}
		<LoadFailed onretry={model.load} />
	{:else if !model.loaded}
		<Skeleton variant="text" lines={3} />
	{:else}
		<ul>
			{#each model.list as a (a.id)}
				<li>
					<div class="who">
						<span class="line">
							<span class="name" title={a.name}><bdi>{a.name}</bdi></span>
							{#if a.id === me}<Badge tone="accent">{m.instance_admins_you()}</Badge>{/if}
						</span>
						<!-- the login tells two people of one name apart: it wraps and is never cut -->
						<span class="meta">{a.login} · {a.email}</span>
					</div>
					<Badge tone={a.canManage ? 'base' : 'alert'}>{a.canManage ? m.instance_admins_can() : m.instance_admins_cannot()}</Badge>
					<Button size={28} scheme="w" variant="plain" onclick={() => (model.asking = a)}>{m.instance_admins_remove()}</Button>
				</li>
			{/each}
		</ul>
		<p class="hint">{m.instance_admins_can_hint()}</p>
	{/if}
</SettingsCard>

<Modal open={!!model.asking} onclose={() => (model.asking = undefined)} title={m.instance_admins_remove()}>
	{#if model.asking}
		<!-- captioned: the name is free text and must not read as words of the window -->
		<div class="target">
			<PropertyRow label={m.field_name()}><bdi>{model.asking.name}</bdi></PropertyRow>
			<PropertyRow label={m.field_login()}><bdi>{model.asking.login}</bdi></PropertyRow>
			<PropertyRow label={m.field_email()}><bdi>{model.asking.email}</bdi></PropertyRow>
		</div>
		<p>{model.asking.id === me ? m.instance_admins_confirm_self() : m.instance_admins_confirm()}</p>
	{/if}
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (model.asking = undefined)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" disabled={model.busy} onclick={() => model.remove(me)}>{m.instance_admins_remove()}</Button>
	{/snippet}
</Modal>

<style>
	.hint {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	.hint a {
		color: var(--miso-txt-link);
	}

	ul {
		margin: var(--miso-sp-08) 0;
		padding: 0;
		list-style: none;
	}

	/* a row wraps: the mark and the button go under the person where there is no room beside */
	li {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		justify-content: flex-end;
		gap: var(--miso-sp-12);
		padding: var(--miso-sp-12) 0;
		border-top: 1px solid var(--miso-line-tertiary);
	}

	.who {
		display: flex;
		flex: 1 1 220px;
		flex-direction: column;
		min-width: 0;
		overflow-wrap: anywhere;
	}

	.target {
		overflow-wrap: anywhere;
	}

	.line {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-08);
		min-width: 0;
	}

	.name {
		overflow: hidden;
		font-weight: 600;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.meta {
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
