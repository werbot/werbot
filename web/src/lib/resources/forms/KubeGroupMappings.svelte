<script lang="ts" module>
	/** text: one cluster group per line; left: the groups field has been left, so an empty one is an error */
	export type KubeRow = { teamId: string; text: string; left?: boolean };
</script>

<script lang="ts">
	import { Button, type SelectOption } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { groupNames, groupsError } from '../kube.js';

	// the server takes at most this many
	const maxRows = 64;

	interface Props {
		teamOptions: SelectOption[];
		rows: KubeRow[];
	}

	let { teamOptions, rows = $bindable() }: Props = $props();

	const id = $props.id();

	// a team that is gone, or not listed yet, still shows as what is saved
	const optionsFor = (teamId: string) => (!teamId || teamOptions.some((o) => o.value === teamId) ? teamOptions : [...teamOptions, { value: teamId, label: teamId }]);
</script>

<div class="groups" role="group" aria-labelledby={id}>
	<div class="head">
		<div>
			<span class="title" {id}>{m.resources_kube_groups()}</span>
			<p class="hint">{m.resources_kube_groups_hint()}</p>
		</div>
		<Button type="button" scheme="g" variant="plain" size={40} iconLeft="plus" disabled={rows.length >= maxRows} onclick={() => rows.push({ teamId: '', text: '' })}>
			{m.resources_kube_group_add()}
		</Button>
	</div>
	{#each rows as row, i (row)}
		{@const names = groupNames(row.text)}
		<div class="row" role="group" aria-label={m.resources_kube_group_row({ number: i + 1 })}>
			<FilledSelect label={m.resources_site_role_team()} options={optionsFor(row.teamId)} bind:value={row.teamId} />
			<FormField
				label={m.resources_kube_group_names()}
				bind:value={row.text}
				multiline
				rows={2}
				spellcheck="false"
				autocomplete="off"
				onblur={() => (row.left = true)}
				error={names.length || (row.teamId && (row.left || row.text)) ? groupsError(names) : ''}
			/>
			<Button type="button" scheme="g" variant="plain" size={40} icon="trash" aria-label={m.resources_kube_group_remove()} onclick={() => rows.splice(i, 1)} />
		</div>
	{/each}
</div>

<style>
	.groups {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.head {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: var(--miso-sp-12);
	}

	/* a column: an inline title would take the taller line of the body font */
	.head > div {
		display: flex;
		flex-direction: column;
		min-width: 0;
	}

	.title {
		font: var(--miso-font-ui-13-semi);
	}

	.row {
		display: grid;
		grid-template-columns: repeat(2, minmax(0, 1fr)) auto;
		gap: var(--miso-sp-12);
		align-items: start;
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
