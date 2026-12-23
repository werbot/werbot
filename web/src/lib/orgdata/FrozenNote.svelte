<script lang="ts">
	import { page } from '$app/state';
	import { frozenNote } from './lifecycle.js';

	// the last line of a dialog that removes something: a frozen plan adds nothing back
	const note = $derived(frozenNote(page.data.features?.planState));
</script>

{#if note}<p>{note}</p>{/if}
