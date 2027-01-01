<script lang="ts">
	import { page } from '$app/state';
	import SessionDetail from '#lib/sessions/SessionDetail.svelte';
</script>

<!-- a link between a parent and a child keeps the route: every session gets state of its own -->
{#key page.params.id}
	<SessionDetail id={page.params.id ?? ''} />
{/key}
