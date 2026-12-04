<script lang="ts">
	import { Button, Icon, Label, Modal, SettingsCard, toast } from '#lib/ui/index.js';
	import { cas } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { ago } from '#lib/format.js';
	import type { OrgCA } from '#lib/gen/werbot/v1/ca_pb.js';
	import { rotationNeedsForce } from './hosts.js';
	import CopyKey from './CopyKey.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let { ca = $bindable() }: { ca: OrgCA } = $props();

	// the modal open: start a rotation, or finish one although hosts are pending
	let confirming = $state<'start' | 'force' | null>(null);
	let busy = $state(false);
	const target = $derived(ca.purpose === 'target');
	const rotating = $derived(ca.rotationState === 'rotating');
	const needsForce = $derived(rotating && rotationNeedsForce(ca, new Date()));

	async function step(run: () => Promise<{ ca?: OrgCA }>) {
		confirming = null;
		busy = true;
		try {
			const res = await run();
			if (res.ca) ca = res.ca;
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(e);
		}
		busy = false;
	}

	const start = () => step(() => cas.startRotation({ purpose: ca.purpose }));
	const finish = (force = false) => step(() => cas.finishRotation({ purpose: ca.purpose, force }));
</script>

<SettingsCard>
	{#snippet header()}
		<span class="head">
			<span class="head__icon"><Icon name="locker" size={20} /></span>
			<span class="head__title">{target ? m.ca_target() : m.ca_host()}</span>
			<Label variant="soft" size={20} color={rotating ? 'orange' : 'green'}><span class="state"><span class="state__dot"></span>{rotating ? m.ca_state_rotating() : m.ca_state_active()}</span></Label>
			<span class="head__meta">{rotating ? m.ca_generation_next({ from: ca.generation, to: ca.generation + 1 }) : m.ca_generation_n({ n: ca.generation })}</span>
		</span>
	{/snippet}
	<div class="body">
		<p class="hint">{target ? m.ca_target_hint() : m.ca_host_hint()}</p>

		{#if rotating}
			<ol class="steps">
				<li class="st st--done">
					<span class="st__name"><Icon name="done" size={16} />{m.ca_step_started()}</span>
					<span>{m.ca_step_started_at({ ago: ago(ca.rotationStartedAt) })}</span>
				</li>
				<li class={['st', ca.hostsPending > 0 ? 'st--now' : 'st--done']}>
					<span class="st__name"><Icon name={ca.hostsPending > 0 ? 'timer-play' : 'done'} size={16} />{m.ca_step_renew()}</span>
					<span>{ca.hostsPending > 0 ? m.ca_hosts_pending_n({ count: ca.hostsPending }) : m.ca_hosts_all_renewed()}</span>
				</li>
				<li class={['st', ca.hostsPending > 0 ? 'st--next' : 'st--now']}>
					<span class="st__name"><Icon name="done_all" size={16} />{m.ca_step_finish()}</span>
					<span>{m.ca_step_finish_hint()}</span>
				</li>
			</ol>
		{/if}

		<div class="key">
			<span class="cap">{m.ca_public_key()}</span>
			<CopyKey line value={ca.publicKey} />
		</div>
		{#if ca.nextPublicKey}
			<div class="key">
				<span class="cap">{m.ca_next_key()}</span>
				<CopyKey line value={ca.nextPublicKey} />
			</div>
		{/if}
		{#if target}
			<div class="key">
				<span class="cap">{m.ca_sshd_line()}</span>
				<CopyKey line value="TrustedUserCAKeys /etc/ssh/werbot/target_ca.pub" />
			</div>
		{/if}

		<div class="foot">
			{#if rotating}
				<Button size={40} variant="solid" disabled={busy || needsForce} onclick={() => finish()}>{m.ca_finish_rotation()}</Button>
				{#if needsForce}
					<Button size={40} scheme="w" variant="plain" disabled={busy} onclick={() => (confirming = 'force')}>{m.ca_finish_anyway()}</Button>
				{/if}
			{:else}
				<Button size={40} scheme="g" variant="invert" disabled={busy} onclick={() => (confirming = 'start')}>{m.ca_rotate()}</Button>
			{/if}
		</div>
	</div>
</SettingsCard>

<Modal open={confirming === 'start'} onclose={() => (confirming = null)} title={m.ca_rotate_title({ name: target ? m.ca_target() : m.ca_host() })}>
	<p>{target ? m.ca_rotate_confirm_target() : m.ca_rotate_confirm_host()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (confirming = null)}>{m.common_cancel()}</Button>
		<Button size={40} variant="solid" onclick={start}>{m.ca_start_rotation()}</Button>
	{/snippet}
</Modal>

<Modal open={confirming === 'force'} onclose={() => (confirming = null)} title={m.ca_finish_anyway_title()}>
	<p>{m.ca_force_confirm({ count: ca.hostsPending })}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (confirming = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={() => finish(true)}>{m.ca_finish_rotation()}</Button>
	{/snippet}
</Modal>

<style>
	.head {
		display: flex;
		flex: 1;
		flex-wrap: wrap;
		align-items: center;
		gap: 6px 10px;
		min-width: 0;
	}

	.head__icon {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 36px;
		height: 36px;
		color: var(--miso-txt-tertiary);
	}

	.head__title {
		font: var(--miso-font-ui-16-semi);
		color: var(--miso-txt-primary);
	}

	.head__meta {
		margin-left: auto;
		padding-right: 8px;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.state {
		display: inline-flex;
		align-items: center;
		gap: 5px;
	}

	.state__dot {
		width: 6px;
		height: 6px;
		border-radius: 50%;
		background: currentColor;
	}

	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-16);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	.key {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-04);
	}

	.cap {
		font: var(--miso-font-ui-11-semi);
		letter-spacing: 0.04em;
		text-transform: uppercase;
		color: var(--miso-txt-tertiary);
	}

	.steps {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
		gap: var(--miso-sp-08);
		margin: 0;
		padding: 0;
		list-style: none;
	}

	.st {
		display: flex;
		flex-direction: column;
		gap: 2px;
		padding: 10px 12px;
		border-radius: var(--miso-radius-08);
		background: var(--miso-cont-mid);
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	.st__name {
		display: inline-flex;
		align-items: center;
		gap: 6px;
		font: var(--miso-font-ui-13-semi);
		color: var(--miso-txt-primary);
	}

	.st--done .st__name {
		color: var(--miso-txt-new);
	}

	.st--now {
		background: var(--miso-cont-top);
		box-shadow: inset 0 0 0 1.5px var(--miso-txt-notice);
	}

	.st--now .st__name {
		color: var(--miso-txt-notice-major);
	}

	.st--next {
		color: var(--miso-txt-tertiary);
	}

	.st--next .st__name {
		color: var(--miso-txt-tertiary);
	}

	.foot {
		display: flex;
		flex-wrap: wrap;
		gap: var(--miso-sp-08);
	}
</style>
