<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { Badge, Table } from '#lib/ui/index.js';
	import { sessions } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { Session } from '#lib/gen/werbot/v1/session_pb.js';
	import { fmt } from '#lib/format.js';
	import Ago from '#lib/Ago.svelte';
	import Pager from '#lib/Pager.svelte';
	import { PAGE_SIZE, pageHref, pageParam } from '#lib/pager.js';
	import { hiddenText } from '#lib/support-access.js';
	import { m } from '#lib/paraglide/messages.js';

	/** a new object, as after a terminate, loads the list again; the old rows stay until the answer */
	let { parent }: { parent: Session } = $props();

	let list = $state.raw<Session[]>([]);
	let total = $state(0);
	const pageNo = $derived(pageParam(page.url));
	let failed = $state(false);
	// Retry bumps it to re-run the load effect
	let attempt = $state(0);
	let heading = $state<HTMLElement>();
	// the page of the rows on screen; 0 before the first answer
	let shown = 0;

	// reloads on a page change or a reloaded parent; a superseded answer is dropped
	$effect(() => {
		void attempt;
		failed = false;
		let stale = false;
		const asked = pageNo;
		sessions.listSessions({ parentId: parent.id, page: asked, pageSize: PAGE_SIZE }).then(
			(r) => {
				if (stale) return;
				({ sessions: list, total } = r);
				// another page starts at the head of the list; a first load or a reload leaves the reader alone
				if (shown && shown !== asked) heading?.scrollIntoView({ block: 'center' });
				shown = asked;
				// a page past the last (a stale link) falls back to the first
				if (list.length === 0 && pageNo > 1) goto(pageHref(page.url, 1), { replace: true, reset: false });
			},
			(e) => {
				if (stale) return;
				failed = true;
				failToast(e);
			}
		);
		return () => (stale = true);
	});
</script>

<!-- nothing while it loads: almost every session has no children, and a placeholder would only flash -->
{#if failed}
	<LoadFailed onretry={() => attempt++} />
{:else if list.length > 0}
	<section>
		<h3 bind:this={heading}>{m.sessions_children()}</h3>
		<Table>
			{#snippet header()}
				<th>{m.sessions_target()}</th>
				<th>{m.sessions_col_command()}</th>
				<th>{m.sessions_col_started()}</th>
				<th>{m.sessions_col_state()}</th>
			{/snippet}
			{#each list as s (s.id)}
				<tr>
					<td class="target">
						<!-- the target tells the links apart; the kind alone repeats -->
						<a class="row-name" href={`/activity/sessions/${s.id}`}>{s.target || s.kind || s.id}</a>
						{#if s.target}<div class="muted">{s.kind}</div>{/if}
					</td>
					<!-- a command may be 64 KiB: the whole one is on the page of the child -->
					<td><code>{s.command.length > 80 ? s.command.slice(0, 80) + '…' : hiddenText(s.command, s.textHidden)}</code></td>
					<td class="muted"><Ago ts={s.startedAt} /></td>
					<td class="nowrap">
						{#if s.gatewayAway}
							<Badge tone="upcoming">{m.sessions_gateway_away()}</Badge>
						{:else if s.endedAt}
							<span title={fmt(s.endedAt)}>{m.sessions_status_ended()}</span>
						{:else}
							<Badge tone="accent">{m.sessions_status_active()}</Badge>
						{/if}
						{#if s.endRequested}<Badge tone="upcoming">{m.sessions_end_requested()}</Badge>{/if}
					</td>
				</tr>
			{/each}
		</Table>
		<Pager {total} keepScroll />
	</section>
{/if}

<style>
	code {
		font-family: var(--miso-font-mono);
		font-size: 12px;
		overflow-wrap: anywhere;
	}

	.target {
		overflow-wrap: anywhere;
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	.nowrap {
		white-space: nowrap;
	}
</style>
