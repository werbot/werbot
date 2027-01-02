<script lang="ts">
	import { Badge, Label } from '#lib/ui/index.js';
	import { elapsed } from '#lib/format.js';
	import type { Session } from '#lib/gen/werbot/v1/session_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import Ago from '#lib/Ago.svelte';
	import DashCard from './DashCard.svelte';
	import DashRow from './DashRow.svelte';
	import type { Slot } from './dashboard';

	let { recent }: { recent: Slot<Session[]> } = $props();
</script>

<DashCard
	title={m.dashboard_recent_sessions()}
	icon="history"
	href="/activity/sessions"
	slot={recent}
	empty={{ icon: 'history', title: m.dashboard_no_sessions() }}
>
	{#snippet children(list)}
		<ul>
			{#each list as s (s.id)}
				<DashRow href={`/activity/sessions/${s.id}`} title={s.resourceName || s.id} icon="person" avatar={s.userLogin} online={!s.endedAt}>
					{#snippet meta()}
						<span class="session-login">{s.userLogin || '—'}</span>
						{#if s.kind}<Label variant="soft" size={16}>{s.kind}</Label>{/if}
					{/snippet}
					{#snippet trail()}
						{#if s.gatewayAway}
							<Badge tone="upcoming">{m.sessions_gateway_away()}</Badge>
						{:else if s.endedAt}
							<span class="span">{elapsed(s.startedAt, s.endedAt)}</span>
						{:else}
							<Badge tone="accent">{m.sessions_status_active()}</Badge>
						{/if}
						<Ago ts={s.startedAt} />
					{/snippet}
				</DashRow>
			{/each}
		</ul>
	{/snippet}
</DashCard>

<style>
	.span {
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-secondary);
	}

	/* on a narrow screen the login is cut, not the badge of the kind behind it */
	@media (max-width: 1023.98px) {
		:global(.lead__sub:has(> .session-login)) {
			display: flex;
			align-items: center;
		}

		.session-login {
			overflow: hidden;
			text-overflow: ellipsis;
		}
	}
</style>
