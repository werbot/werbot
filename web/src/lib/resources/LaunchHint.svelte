<script lang="ts">
	import { m } from '#lib/paraglide/messages.js';
	import { splitHint } from './presets.js';

	/** the preset's hint, its placeholders filled */
	let { hint }: { hint: string } = $props();

	const parts = $derived(splitHint(hint));
</script>

<!-- the command stands alone, so that it copies alone; the script it runs follows -->
<div>{m.resources_launch_hint()}: <code>{parts.command}</code></div>
{#if parts.script}
	<div>{m.resources_site_script_hint({ file: parts.file })}</div>
	<pre><code>{`#!/bin/sh\n${parts.script}`}</code></pre>
{/if}

<style>
	pre {
		margin: var(--miso-sp-04) 0 0;
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
</style>
