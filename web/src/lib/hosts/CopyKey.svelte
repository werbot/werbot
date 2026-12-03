<script lang="ts">
	import { Button } from '#lib/ui/index.js';
	import { failToast } from '#lib/errors.js';
	import { m } from '#lib/paraglide/messages.js';

	// a key, token or command with a copy button; failed is the toast when the clipboard refuses
	let { value, label = m.ca_copy(), failed = m.ca_copy_failed() }: { value: string; label?: string; failed?: string } = $props();
	let copied = $state(false);

	async function copy() {
		try {
			await navigator.clipboard.writeText(value);
			copied = true;
		} catch {
			failToast(failed);
		}
	}
</script>

<div class="key">
	<code>{value}</code>
	<Button size={40} variant="plain" iconLeft="content_copy" onclick={copy}>{copied ? m.ca_copied() : label}</Button>
</div>

<style>
	.key {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-08);
		min-width: 0;
	}

	code {
		flex: 1;
		min-width: 0;
		overflow-wrap: anywhere;
		user-select: all;
		font: var(--miso-font-ui-12-reg);
	}
</style>
