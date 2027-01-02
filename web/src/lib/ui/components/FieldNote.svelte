<script lang="ts">
	interface Props {
		/** for the control's aria-describedby */
		id: string;
		hint?: string;
		/** shown instead of the hint */
		error?: string;
	}

	let { id, hint, error = '' }: Props = $props();

	const note = $derived(error || hint);
</script>

<!-- the line under a field: its hint, or what is wrong with it -->
{#if note}<p {id} class={['miso-note', error && 'miso-note--error']}>{note}</p>{/if}

<style>
	.miso-note {
		margin: 0;
		padding: 0 var(--miso-sp-04);
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.miso-note--error {
		color: var(--miso-txt-alert-major);
	}
</style>
