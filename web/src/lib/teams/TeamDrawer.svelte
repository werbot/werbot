<script lang="ts">
	import { Button, Chip, Drawer, InlineEdit, PropertyRow } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import type { Member } from '#lib/gen/werbot/v1/member_pb.js';
	import type { Team } from '#lib/gen/werbot/v1/team_pb.js';
	import { keepLast } from '#lib/keepLast.svelte.js';
	import { isMe } from '#lib/me.js';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		team: Team | null;
		people: Member[];
		nameOf: (id: string) => string;
		loginOf: (id: string) => string;
		onrename: (name: string) => void;
		onadd: (userId: string) => void;
		onremove: (userId: string) => void;
		ondelete: () => void;
		onclose: () => void;
	}

	let { team, people, nameOf, loginOf, onrename, onadd, onremove, ondelete, onclose }: Props = $props();

	let pick = $state('');
	const shown = keepLast(() => team);

	const candidates = $derived(
		people
			.filter((p) => shown.value && !shown.value.memberUserIds.includes(p.user?.id ?? ''))
			.map((p) => ({ value: p.user?.id ?? '', label: p.user?.name ?? '' }))
	);
</script>

<Drawer bind:open={() => !!team, (v) => !v && onclose()} resizable snapPoints={[480, 720]} width={480} title={m.teams_title()}>
	{#if shown.value}
		{@const team = shown.value}
		<!-- Escape cancels the edit only: stop it before it reaches the drawer's window listener -->
		<div class="head" role="presentation" onkeydown={(e) => e.key === 'Escape' && e.stopPropagation()}>
			<InlineEdit variant="title" value={team.name} onsave={onrename} />
		</div>
		<PropertyRow label={m.members_title()}>
			<div class="chips">
				{#each team.memberUserIds as id (id)}
					<span class={['chip', isMe(loginOf(id)) && 'wb-me']}><Chip deletable avatar={loginOf(id)} ondelete={() => onremove(id)}>{nameOf(id)}</Chip></span>
				{/each}
			</div>
		</PropertyRow>
		<div class="add">
			<FilledSelect label={m.teams_add_member()} options={candidates} bind:value={pick} onchange={(v) => { onadd(v); pick = ''; }} />
		</div>
	{/if}
	{#snippet footer()}
		<Button scheme="w" variant="solid" size={40} iconLeft="trash" onclick={ondelete}>{m.teams_delete()}</Button>
	{/snippet}
</Drawer>

<style>
	.head {
		margin-bottom: var(--miso-sp-16);
	}

	.add {
		margin-top: var(--miso-sp-16);
	}

	/* the wrapper only carries .wb-me; the chips stay flex items of .chips */
	.chip {
		display: contents;
	}

	.chips {
		display: flex;
		flex-wrap: wrap;
		gap: var(--miso-sp-08);
	}
</style>
