<script lang="ts">
	import { onMount } from 'svelte';
	import { Button, FilledField, type SelectOption } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import { teams } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { m } from '#lib/paraglide/messages.js';

	// the server takes at most this many
	const maxRules = 32;

	interface Props {
		/** the roles the application knows, the default one first; empty: any text */
		roles: readonly string[];
		rules: { teamId: string; role: string }[];
	}

	let { roles, rules = $bindable() }: Props = $props();

	const id = $props.id();

	let teamOptions = $state.raw<SelectOption[]>([]);
	onMount(() => {
		teams.listTeams({}).then((r) => (teamOptions = r.teams.map((t) => ({ value: t.id, label: t.name }))), failToast);
	});
</script>

<div class="rules" role="group" aria-labelledby={id}>
	<div class="head">
		<span class="title" {id}>{m.resources_site_role_rules()}</span>
		{#if roles.length}<span class="hint">{m.resources_site_role_default({ role: roles[0] })}</span>{/if}
		<Button type="button" scheme="g" variant="plain" size={40} iconLeft="plus" disabled={rules.length >= maxRules} onclick={() => rules.push({ teamId: '', role: '' })}>
			{m.resources_site_role_add()}
		</Button>
	</div>
	<p class="hint">{m.resources_site_role_order()}</p>
	{#each rules as rule, i (rule)}
		<div class="rule">
			<FilledSelect label={m.resources_site_role_team()} options={teamOptions} bind:value={rule.teamId} />
			{#if roles.length}
				<FilledSelect label={m.resources_site_role_role()} options={roles.map((r) => ({ value: r, label: r }))} bind:value={rule.role} />
			{:else}
				<FilledField label={m.resources_site_role_role()} bind:value={rule.role} maxlength={64} />
			{/if}
			<Button type="button" scheme="g" variant="plain" size={40} icon="trash" aria-label={m.resources_site_role_remove()} onclick={() => rules.splice(i, 1)} />
		</div>
	{/each}
</div>

<style>
	.rules {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.head {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-12);
	}

	.head :global(.miso-btn) {
		margin-left: auto;
	}

	.title {
		font: var(--miso-font-ui-13-semi);
	}

	.rule {
		display: grid;
		grid-template-columns: repeat(2, minmax(0, 1fr)) auto;
		gap: var(--miso-sp-12);
		align-items: center;
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
