<script lang="ts">
	import { Badge, Table, type BadgeTone } from '#lib/ui/index.js';
	import type { ApprovalVote } from '#lib/gen/werbot/v1/access_request_pb.js';
	import { fmt } from '#lib/format.js';
	import { m } from '#lib/paraglide/messages.js';

	let { votes }: { votes: ApprovalVote[] } = $props();

	const decisions: Record<string, [BadgeTone, () => string]> = {
		approve: ['accent', m.requests_vote_approve],
		deny: ['alert', m.requests_vote_deny]
	};
</script>

<div class="scroll">
	<Table>
		{#snippet header()}
			<th>{m.requests_vote_user()}</th>
			<th>{m.requests_vote_step()}</th>
			<th>{m.requests_vote_decision()}</th>
			<th>{m.requests_vote_via()}</th>
			<th>{m.requests_comment()}</th>
			<th>{m.requests_vote_time()}</th>
		{/snippet}
		{#each votes as v (v.userId)}
			{@const [tone, label] = decisions[v.decision] ?? ['ghost', () => v.decision]}
			<tr>
				<td class="wrap">{v.userLogin || '—'}</td>
				<td>{v.step + 1}</td>
				<td class="nowrap"><Badge {tone}>{label()}</Badge></td>
				<td>{v.via}</td>
				<td class="comment">{v.comment}</td>
				<td class="nowrap muted">{fmt(v.createdAt)}</td>
			</tr>
		{/each}
	</Table>
</div>

<style>
	.scroll {
		overflow-x: auto;
	}

	.nowrap {
		white-space: nowrap;
	}

	.muted {
		color: var(--miso-txt-secondary);
	}

	.comment {
		overflow-wrap: anywhere;
	}
</style>
