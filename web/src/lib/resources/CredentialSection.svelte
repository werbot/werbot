<script lang="ts">
	import type { Snippet } from 'svelte';

	interface Props {
		/** the id of the heading the section is labelled by */
		id: string;
		title: string;
		/** the badges of the stored credential */
		status: Snippet;
		/** the hint and the form */
		children: Snippet;
	}

	let { id, title, status, children }: Props = $props();
</script>

<!-- a credential slot besides the primary one: heading, status line, hint and form -->
<section aria-labelledby={id}>
	<h3 {id}>{title}</h3>
	<p class="status">{@render status()}</p>
	{@render children()}
</section>

<style>
	section,
	section :global(form) {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		max-width: 480px;
	}

	section {
		margin-top: var(--miso-sp-24);
	}

	h3 {
		margin: 0;
		font: var(--miso-font-ui-14-semi);
	}

	.status {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-08);
		margin: 0;
	}
</style>
