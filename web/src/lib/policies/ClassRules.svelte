<script lang="ts">
	import { onMount } from 'svelte';
	import { Button, Drawer, EmptyState, Modal, Skeleton, Table, toast } from '#lib/ui/index.js';
	import CellLead from '#lib/CellLead.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import FormField from '#lib/FormField.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import { failToast } from '#lib/errors.js';
	import { policy } from '#lib/api.js';
	import type { ClassRule } from '#lib/gen/werbot/v1/policy_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import ClassChips from './ClassChips.svelte';
	import ClassPicker from './ClassPicker.svelte';

	interface Props {
		/** the drawer with a new override is open (the page toolbar opens it) */
		adding?: boolean;
		/** the number of overrides once loaded, for the tab counter */
		count?: number;
	}

	let { adding = $bindable(false), count = $bindable() }: Props = $props();

	let list = $state<ClassRule[]>([]);
	let loaded = $state(false);
	let failed = $state(false);
	let pattern = $state('');
	let classes = $state<string[]>([]);
	let menuOpen = $state('');
	let removing = $state<ClassRule | null>(null);

	const load = () =>
		policy.listClassRules({}).then(
			(r) => ((list = r.rules), (count = r.rules.length), (failed = false), (loaded = true)),
			(e) => ((failed = true), failToast(e))
		);

	// every opening starts from an empty form
	$effect(() => {
		if (adding) {
			pattern = '';
			classes = [];
		}
	});

	async function add(e: SubmitEvent) {
		e.preventDefault();
		try {
			await policy.createClassRule({ pattern: pattern.trim(), classes });
			toast({ tone: 'success', text: m.common_saved() });
			adding = false;
		} catch (err) {
			failToast(err); // the drawer stays open for a retry
		}
		await load();
	}

	async function remove() {
		const rule = removing;
		removing = null;
		if (!rule) return;
		try {
			await policy.deleteClassRule({ id: rule.id });
			toast({ tone: 'success', text: m.common_deleted() });
		} catch (e) {
			failToast(e);
		}
		await load();
	}

	onMount(load);
</script>

<!-- root siblings: on a flush PageBody the table bleeds to the work-area edges -->
{#if failed}
	<LoadFailed onretry={load} />
{:else if !loaded}
	<Skeleton variant="text" lines={2} />
{:else if list.length === 0}
	<EmptyState icon="editor/checklist" title={m.policies_class_rules_empty()}>
		{#snippet actions()}
			<Button variant="solid" size={40} iconLeft="plus" onclick={() => (adding = true)}>{m.policies_class_rules_add()}</Button>
		{/snippet}
	</EmptyState>
{:else}
	<Table>
		{#snippet header()}
			<th>{m.policies_class_rules_pattern()}</th>
			<th>{m.policies_commands_classes()}</th>
			<th></th>
		{/snippet}
		{#each list as r (r.id)}
			<tr>
				<td><CellLead icon="editor/checklist">{r.pattern}</CellLead></td>
				<td><ClassChips classes={r.classes} /></td>
				<td class="more">
					<RowMenu label={m.policies_class_rules_delete()} onselect={() => (removing = r)} bind:open={() => menuOpen === r.id, (v) => (menuOpen = v ? r.id : '')} />
				</td>
			</tr>
		{/each}
	</Table>
{/if}

<Modal open={removing !== null} onclose={() => (removing = null)} title={m.policies_class_rules_delete()}>
	<p>{m.policies_class_rules_delete_confirm()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (removing = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{m.policies_class_rules_delete()}</Button>
	{/snippet}
</Modal>

<Drawer bind:open={adding} width={560} title={m.policies_class_rules_add()}>
	{#if adding}
		<form id="class-rule" onsubmit={add}>
			<FormField label={m.policies_class_rules_pattern()} placeholder="./deploy.sh" bind:value={pattern} required maxlength={255} />
			<ClassPicker bind:selected={classes} />
			<p class="hint">{m.policies_class_rules_hint()}</p>
		</form>
	{/if}
	{#snippet footer()}
		<span class="grow"></span>
		<Button size={40} scheme="g" variant="plain" onclick={() => (adding = false)}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="class-rule" variant="solid" disabled={classes.length === 0}>{m.policies_class_rules_add()}</Button>
	{/snippet}
</Drawer>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.more {
		text-align: right;
	}

	.grow {
		flex: 1;
	}
</style>
