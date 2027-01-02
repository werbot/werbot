<script lang="ts">
	import { isConsole } from '#lib/apps/console.js';
	import { m } from '#lib/paraglide/messages.js';
	import { typeIcon } from '#lib/resources/icons.js';
	import type { AccessibleResource } from '#lib/gen/werbot/v1/resource_pb.js';
	import DashCard from './DashCard.svelte';
	import DashRow from './DashRow.svelte';
	import type { Slot } from './dashboard';

	/** resources the caller may open in the browser: applications (kind http) and cloud consoles */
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
				{@const cloud = isConsole(r.type)}
				<DashRow href={`/apps/${r.id}/${cloud ? 'console' : 'open'}`} title={r.name} icon={cloud ? typeIcon(r.type) : 'external'}>
					{#snippet meta()}<span>{cloud ? m.apps_open_console() : m.apps_open_button()}</span>{/snippet}
				</DashRow>
			{/each}
		</ul>
	{/snippet}
</DashCard>
