<script lang="ts">
	import { m } from '#lib/paraglide/messages.js';
	import type { AccessibleResource } from '#lib/gen/werbot/v1/resource_pb.js';
	import DashCard from './DashCard.svelte';
	import DashRow from './DashRow.svelte';
	import type { Slot } from './dashboard';

	/** resources the caller may open in the browser as applications (kind http) */
	let { accessible }: { accessible: Slot<AccessibleResource[]> } = $props();
</script>

<DashCard
	title={m.dashboard_apps()}
	icon="external"
	href="/resources"
	slot={accessible}
>
	{#snippet children(list)}
		<ul>
			{#each list as r (r.id)}
				<DashRow href={`/apps/${r.id}/open`} title={r.name} icon="external">
					{#snippet meta()}<span>{m.apps_open_button()}</span>{/snippet}
				</DashRow>
			{/each}
		</ul>
	{/snippet}
</DashCard>
