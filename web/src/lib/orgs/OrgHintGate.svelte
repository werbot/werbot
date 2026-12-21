<script lang="ts">
	import type { Snippet } from 'svelte';
	import { Banner } from '#lib/ui/index.js';
	import { isolate, type ConsentTarget } from './switch.js';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		/** where the CLI sign-in on the page is approved (consentTarget) */
		target: ConsentTarget;
		/** the consent card */
		children: Snippet;
	}

	let { target, children }: Props = $props();
</script>

<!-- the page never shows the hint itself: only the membership it matched -->
{#if target.kind === 'missing'}
	<Banner tone="alert">{m.org_hint_not_member()}</Banner>
{:else if target.kind === 'restricted'}
	<Banner tone="alert">{m.org_switch_restricted()}</Banner>
{:else}
	<div class="gate">
		{#if target.kind === 'switch'}
			<Banner tone="info">{m.org_consent_switch({ name: isolate(target.org.name) })}</Banner>
		{/if}
		{@render children()}
	</div>
{/if}

<style>
	.gate {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-16);
	}
</style>
