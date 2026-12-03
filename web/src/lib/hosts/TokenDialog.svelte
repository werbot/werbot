<script lang="ts">
	import { Button, FilledField, Modal } from '#lib/ui/index.js';
	import { hosts } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { fmt } from '#lib/format.js';
	import { enrollCommand, joinTokenRequest, labelsValid, type JoinTokenForm } from './hosts.js';
	import CopyKey from './CopyKey.svelte';
	import { m } from '#lib/paraglide/messages.js';

	// the gateway TokenDialog is bound to the gateway API and its env command; this one adds name and labels (Ruling G19)
	let { open = $bindable(), oncreated }: { open: boolean; oncreated: () => void } = $props();

	let form = $state<JoinTokenForm>({ name: '', labels: '', hours: '24', maxUses: '10' });
	// shown once: the token lives only in this dialog
	let created = $state<{ token: string; expires: string }>();

	async function create(e: SubmitEvent) {
		e.preventDefault();
		if (!labelsValid(form.labels)) {
			failToast(m.host_tokens_labels_invalid());
			return;
		}
		try {
			const res = await hosts.createJoinToken(joinTokenRequest(form));
			created = { token: res.token, expires: fmt(res.expiresAt) };
			oncreated();
		} catch (err) {
			failToast(err);
		}
	}
</script>

<Modal bind:open title={m.host_tokens_create()} width={560}>
	{#if created}
		<div class="shown">
			<p>{m.host_tokens_shown_once({ time: created.expires })}</p>
			<CopyKey value={created.token} label={m.host_tokens_copy_token()} failed={m.host_tokens_copy_failed()} />
			<p>{m.host_tokens_command()}</p>
			<CopyKey value={enrollCommand(location.origin)} label={m.host_tokens_copy_command()} failed={m.host_tokens_copy_failed()} />
		</div>
	{:else}
		<form id="host-token-form" onsubmit={create}>
			<FilledField label={m.host_tokens_name()} bind:value={form.name} required maxlength={63} />
			<FilledField label={m.host_tokens_labels()} bind:value={form.labels} />
			<FilledField label={m.host_tokens_expires_in()} type="number" min={1} max={8760} bind:value={form.hours} />
			<FilledField label={m.host_tokens_max_uses()} type="number" min={0} max={100000} bind:value={form.maxUses} />
		</form>
	{/if}
	{#snippet footer()}
		{#if !created}<Button size={40} type="submit" form="host-token-form" variant="solid">{m.host_tokens_create()}</Button>{/if}
	{/snippet}
</Modal>

<style>
	form,
	.shown {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	p {
		margin: 0;
	}
</style>
