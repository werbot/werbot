<script lang="ts">
	import { Badge, Table, type BadgeTone } from '#lib/ui/index.js';
	import type { PlanStep } from '#lib/gen/werbot/v1/agent_pb.js';
	import ClassChips from '#lib/policies/ClassChips.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { hiddenText } from '#lib/support-access.js';

	/** hidden: the server left the texts of the steps empty for support */
	let { steps, hidden = false }: { steps: PlanStep[]; hidden?: boolean } = $props();

	// the policy's decision on each step when the plan was proposed; approval covers only "approval" steps
	const decisions: Record<string, [BadgeTone, () => string]> = {
		allow: ['accent', m.requests_plan_decision_allow],
		approval: ['upcoming', m.requests_plan_decision_approval],
		deny: ['alert', m.requests_plan_decision_deny]
	};
</script>

<div class="scroll">
	<Table>
		{#snippet header()}
			<th>{m.requests_plan_col_resource()}</th>
			<th>{m.requests_plan_col_text()}</th>
			<th>{m.requests_plan_col_classes()}</th>
			<th>{m.requests_plan_col_decision()}</th>
		{/snippet}
		{#each steps as s (s)}
			{@const [tone, label] = decisions[s.decision] ?? ['ghost', () => s.decision]}
			<tr>
				<td class="wrap">{s.resource}</td>
				<td><code>{hiddenText(s.text, hidden)}</code></td>
				<td><ClassChips classes={s.classes} /></td>
				<td class="decision"><Badge {tone}>{label()}</Badge></td>
			</tr>
		{/each}
	</Table>
</div>

<style>
	.scroll {
		overflow-x: auto;
	}

	.decision {
		white-space: nowrap;
	}

	code {
		font-family: var(--miso-font-mono);
		font-size: 12px;
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
</style>
