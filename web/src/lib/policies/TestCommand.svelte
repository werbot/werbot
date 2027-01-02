<script lang="ts">
	import { Badge, InfoBlock, Label, type BadgeTone, type SelectOption } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import { failToast } from '#lib/errors.js';
	import { policy } from '#lib/api.js';
	import type { CommandRule, TestCommandResponse } from '#lib/gen/werbot/v1/policy_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import ClassChips from './ClassChips.svelte';
	import PathChips from './PathChips.svelte';
	import { verdictOf, type Verdict } from './classes.js';
	import { reasonName } from './reasons.js';

	interface Props {
		users: SelectOption[];
		resources: SelectOption[];
		/** the resources whose type takes SQL: the command is a query, without a working folder */
		queryResources: Set<string>;
		/** the resources whose commands run in pods: their working folder is not known */
		podResources: Set<string>;
		rules: CommandRule[];
		/** bound: a user and a resource are chosen, so the Test of the window can be pressed */
		ready?: boolean;
	}

	let { users, resources, queryResources, podResources, rules, ready = $bindable(false) }: Props = $props();

	let userId = $state('');
	let resourceId = $state('');
	let command = $state('');
	let cwd = $state('');
	let result = $state<TestCommandResponse>();
	let policyNames = $state(new Map<string, string>());
	const names = $derived(new Map([...rules.map((r) => [r.id, r.name] as const), ...policyNames]));

	const verdicts: Record<Verdict, { tone: BadgeTone; text: () => string }> = {
		allowed: { tone: 'accent', text: m.policies_test_allowed },
		denied: { tone: 'alert', text: m.policies_test_denied },
		approval: { tone: 'upcoming', text: m.policies_test_needs_approval }
	};
	const verdict = $derived(result ? verdicts[verdictOf(result)] : undefined);
	const sql = $derived(queryResources.has(resourceId));
	const pod = $derived(podResources.has(resourceId));

	$effect(() => {
		ready = !!userId && !!resourceId;
	});

	async function run(e: SubmitEvent) {
		e.preventDefault();
		try {
			const [res, custom, paths, terminals] = await Promise.all([
				policy.testCommand({ subject: { case: 'userId', value: userId }, resourceId, command, cwd: sql || pod ? '' : cwd }),
				policy.listCustomPolicies({}),
				policy.listPathRules({}),
				policy.listTerminalRules({})
			]);
			policyNames = new Map([...custom.policies, ...paths.rules, ...terminals.rules].map((p) => [p.id, p.name]));
			result = res;
		} catch (err) {
			result = undefined;
			failToast(err);
		}
	}
</script>

<!-- the body of the test window: the form, then the verdict; the window's footer submits the form -->
<div class="test">
	<form id="test-command" onsubmit={run}>
		<div class="pair">
			<FilledSelect label={m.policies_test_user()} options={users} bind:value={userId} />
			<FilledSelect label={m.policies_test_resource()} options={resources} bind:value={resourceId} />
		</div>
		{#if sql}
			<FormField label={m.policies_test_sql()} bind:value={command} required maxlength={65536} multiline rows={3} spellcheck="false" />
		{:else}
			<div class={{ pair: !pod }}>
				<FormField label={m.policies_test_command()} bind:value={command} required maxlength={65536} />
				{#if !pod}<FormField label={m.policies_test_cwd()} bind:value={cwd} placeholder="~" maxlength={1024} />{/if}
			</div>
			{#if pod}<p class="hint">{m.policies_test_pod_hint()}</p>{/if}
		{/if}
	</form>
	{#if result && verdict}
		<div class="result" data-testid="test-result">
			<Badge tone={verdict.tone}>{verdict.text()}</Badge>
			<ClassChips classes={result.classes} />
			<PathChips paths={result.paths} />
			{#each result.reasons as r (r)}<Label variant="soft">{reasonName(r, names)}</Label>{/each}
			{#each result.obligations as o (o)}<Label variant="soft" color="yellow">{o}</Label>{/each}
		</div>
		{#if result.message}<InfoBlock>{result.message}</InfoBlock>{/if}
	{/if}
</div>

<style>
	.test,
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.pair {
		display: grid;
		grid-template-columns: repeat(2, minmax(0, 1fr));
		gap: var(--miso-sp-12);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.result {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-08);
	}
</style>
