<script lang="ts">
	import { Button, Tooltip } from '#lib/ui/index.js';
	import { failToast } from '#lib/errors.js';
	import { m } from '#lib/paraglide/messages.js';

	// a key, token or command with a copy button; failed is the toast when the clipboard refuses.
	// line: one line in a filled box, cut with an ellipsis, and an icon button (the full value is in the tooltip)
	let {
		value,
		label = m.ca_copy(),
		failed = m.ca_copy_failed(),
		line = false
	}: { value: string; label?: string; failed?: string; line?: boolean } = $props();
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

{#if line}
	<div class="line">
		<code title={value}>{value}</code>
		<Tooltip text={copied ? m.ca_copied() : label}>
			<Button type="button" size={32} scheme="g" variant="plain" iconLeft={copied ? 'done' : 'content_copy'} aria-label={label} onclick={copy} />
		</Tooltip>
	</div>
{:else}
	<div class="key">
		<code>{value}</code>
		<Button type="button" size={40} variant="plain" iconLeft="content_copy" onclick={copy}>{copied ? m.ca_copied() : label}</Button>
	</div>
{/if}

<style>
	/* a command, key or token in the monospace box of .line: it wraps inside the box, the button goes below it when the width is small */
	.key {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		justify-content: flex-end;
		gap: 0 var(--miso-sp-08);
		min-width: 0;
		padding: 0 4px 0 12px;
		border-radius: var(--miso-radius-08);
		background: var(--miso-inp-filled);
	}

	code {
		flex: 1 1 280px;
		min-width: 0;
		padding: 10px 0;
		overflow-wrap: anywhere;
		user-select: all;
		font: var(--miso-font-ui-12-reg);
		font-family: var(--miso-font-mono, monospace);
	}

	.line {
		display: flex;
		align-items: center;
		gap: var(--miso-sp-04);
		min-width: 0;
		height: 40px;
		padding: 0 4px 0 12px;
		border-radius: var(--miso-radius-08);
		background: var(--miso-inp-filled);
	}

	.line code {
		flex: 1;
		padding: 0;
		overflow: hidden;
		white-space: nowrap;
		text-overflow: ellipsis;
	}
</style>
