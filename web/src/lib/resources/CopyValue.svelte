<script lang="ts">
	import CopyKey from '#lib/hosts/CopyKey.svelte';
	import { m } from '#lib/paraglide/messages.js';

	// a captioned value of an identity provider card: what an administrator copies into the other side
	let { label, copy, value }: { label: string; copy: string; value: string } = $props();
</script>

<div class="value">
	<span class="cap">{label}</span>
	<CopyKey line {value} label={copy} failed={m.idp_oidc_copy_failed()} />
</div>

<style>
	.value {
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
</style>
