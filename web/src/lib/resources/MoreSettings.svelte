<script lang="ts">
	import type { Snippet } from 'svelte';
	import { Icon } from '#lib/ui/index.js';
	import { m } from '#lib/paraglide/messages.js';

	/** the fields that few people need, folded; `valid`: the form can be saved */
	let { valid, children }: { valid: boolean; children: Snippet } = $props();

	// Save is disabled: the field that says why is not folded away
	function ontoggle(e: Event) {
		const more = e.currentTarget as HTMLDetailsElement;
		if (!more.open && !valid && more.querySelector(':invalid, [aria-invalid="true"]')) more.open = true;
	}
</script>

<!-- a wrong field on Save: the browser needs it in sight to point at it -->
<details {ontoggle} oninvalidcapture={(e) => (e.currentTarget.open = true)}>
	<summary>{m.resources_more_settings()}<Icon name="chevron-down" size={16} /></summary>
	<div class="fields">{@render children()}</div>
</details>

<style>
	summary {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: var(--miso-sp-08);
		min-height: 40px;
		padding: 0 14px;
		border: 1px solid var(--miso-line-tertiary);
		border-radius: var(--miso-radius-12);
		font: var(--miso-font-ui-13-semi);
		list-style: none;
		cursor: pointer;
	}

	summary::-webkit-details-marker {
		display: none;
	}

	summary:focus-visible {
		outline: none;
		box-shadow: var(--miso-brd-focus);
	}

	details[open] summary > :global(.miso-icon) {
		transform: rotate(180deg);
	}

	.fields {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		padding-top: var(--miso-sp-12);
	}
</style>
