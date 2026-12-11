<script lang="ts">
	import { Banner, Button, Icon, Label, Modal, SettingsCard, toast } from '#lib/ui/index.js';
	import { cas } from '#lib/api.js';
	import { failToast, serverText } from '#lib/errors.js';
	import type { KeyStoreOption } from '#lib/ext/keystores.js';
	import { ago } from '#lib/format.js';
	import type { OrgCA } from '#lib/gen/werbot/v1/ca_pb.js';
	import { caText, rotationNeedsForce } from './hosts.js';
	import CaRotateModal from './CaRotateModal.svelte';
	import CopyKey from './CopyKey.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let { ca = $bindable(), stores }: { ca: OrgCA; stores: KeyStoreOption[] } = $props();

	// the modal open: start a rotation, or finish one before the previous key is out of use
	let confirming = $state<'start' | 'force' | null>(null);
	let busy = $state(false);
	const text = $derived(caText(ca.purpose));
	const target = $derived(ca.purpose === 'target');
	// target and host CAs wait for hosts to renew; the user CA and the OAuth key wait for what the previous key signed to expire
	const hosted = $derived(target || ca.purpose === 'host');
	const rotating = $derived(ca.rotationState === 'rotating');
	// ticks while rotating: the finish window of the user CA and the OAuth key passes on an open page
	let now = $state(new Date());
	$effect(() => {
		if (!rotating) return;
		now = new Date();
		const id = setInterval(() => (now = new Date()), 30_000);
		return () => clearInterval(id);
	});
	const needsForce = $derived(rotating && rotationNeedsForce(ca, now));
	const waiting = $derived(hosted ? ca.hostsPending > 0 : needsForce);
	const storeName = (kind: string) => (kind ? (stores.find((s) => s.kind === kind)?.label ?? kind) : m.ca_key_store_builtin());

	// a failed step keeps its dialog open (and the key store choice) for a retry
	async function step(run: () => Promise<{ ca?: OrgCA }>) {
		busy = true;
		try {
			const res = await run();
			if (res.ca) ca = res.ca;
			confirming = null;
			toast({ tone: 'success', text: m.common_saved() });
		} catch (e) {
			failToast(serverText(e));
		}
		busy = false;
	}

	const start = (keyStore: string) => step(() => cas.startRotation({ purpose: ca.purpose, keyStore }));
	const finish = (force = false) => step(() => cas.finishRotation({ purpose: ca.purpose, force }));
</script>

<SettingsCard>
	{#snippet header()}
		<span class="head">
			<span class="head__icon"><Icon name="locker" size={20} /></span>
			<span class="head__title">{text.name()}</span>
			<Label variant="soft" size={20} color={rotating ? 'orange' : 'green'}><span class="state"><span class="state__dot"></span>{rotating ? m.ca_state_rotating() : m.ca_state_active()}</span></Label>
			<Label variant="soft" size={20} color="coolgrey">{rotating && ca.nextKeyStore !== ca.keyStore ? m.ca_key_store_moving({ from: storeName(ca.keyStore), to: storeName(ca.nextKeyStore) }) : storeName(ca.keyStore)}</Label>
			<span class="head__meta">{rotating ? m.ca_generation_next({ from: ca.generation, to: ca.generation + 1 }) : m.ca_generation_n({ n: ca.generation })}</span>
		</span>
	{/snippet}
	<div class="body">
		<p class="hint">{text.hint()}</p>
		{#if ca.purpose === 'oauth'}<Banner tone="info">{m.ca_oauth_rotation_hint()}</Banner>{/if}

		{#if rotating}
			<ol class="steps">
				<li class="st st--done">
					<span class="st__name"><Icon name="done" size={16} />{m.ca_step_started()}</span>
					<span>{m.ca_step_started_at({ ago: ago(ca.rotationStartedAt) })}</span>
				</li>
				<li class={['st', waiting ? 'st--now' : 'st--done']}>
					<span class="st__name"><Icon name={waiting ? 'timer-play' : 'done'} size={16} />{hosted ? m.ca_step_renew() : m.ca_step_expire()}</span>
					{#if hosted}
						<span>{waiting ? m.ca_hosts_pending_n({ count: ca.hostsPending }) : m.ca_hosts_all_renewed()}</span>
					{:else}
						<span>{waiting ? m.ca_step_expire_pending() : m.ca_step_expire_done()}</span>
					{/if}
				</li>
				<li class={['st', waiting ? 'st--next' : 'st--now']}>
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

<CaRotateModal open={confirming === 'start'} purpose={ca.purpose} {stores} {busy} onclose={() => (confirming = null)} onstart={start} />

<Modal open={confirming === 'force'} onclose={() => (confirming = null)} title={m.ca_finish_anyway_title()}>
	<p>{text.force(ca.hostsPending)}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (confirming = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" disabled={busy} onclick={() => finish(true)}>{m.ca_finish_rotation()}</Button>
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
