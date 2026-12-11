<script lang="ts">
	import { Banner, Button, Modal } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import type { KeyStoreOption } from '#lib/ext/keystores.js';
	import { caText } from './hosts.js';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		open: boolean;
		purpose: string;
		/** the key stores the next key may move into; none hides the choice */
		stores: KeyStoreOption[];
		/** a start is under way */
		busy: boolean;
		onclose: () => void;
		/** starts the rotation; "" keeps the next key built in */
		onstart: (keyStore: string) => void;
	}

	let { open, purpose, stores, busy, onclose, onstart }: Props = $props();

	// "" (built in) again each time the dialog opens or closes: a past choice is never preselected
	let keyStore = $derived.by(() => {
		void open;
		return '';
	});
	const options = $derived([{ value: '', label: m.ca_key_store_builtin() }, ...stores.map((s) => ({ value: s.kind, label: s.label }))]);
	const text = $derived(caText(purpose));
</script>

<Modal {open} {onclose} title={m.ca_rotate_title({ name: text.name() })}>
	<div class="body">
		<p>{text.confirm()}</p>
		{#if stores.length}
			<FilledSelect label={m.ca_key_store()} {options} bind:value={keyStore} />
			{#if keyStore}<Banner tone="info">{m.ca_kms_latency_hint()}</Banner>{/if}
		{/if}
	</div>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={onclose}>{m.common_cancel()}</Button>
		<Button size={40} variant="solid" disabled={busy} onclick={() => onstart(keyStore)}>{m.ca_start_rotation()}</Button>
	{/snippet}
</Modal>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-16);
	}

	.body p {
		margin: 0;
	}
</style>
