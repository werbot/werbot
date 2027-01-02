<script lang="ts">
	import { Button, Drawer, InlineEdit } from '#lib/ui/index.js';
	import FilledMultiSelect from '#lib/FilledMultiSelect.svelte';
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

	const shown = keepLast(() => team);

	// every person is an option: the field takes the members out of its list
	const options = $derived(
		[...new Set([...(shown.value?.memberUserIds ?? []), ...people.map((p) => p.user?.id ?? '')])].map((id) => ({
			value: id,
			label: nameOf(id),
			avatar: loginOf(id),
			tagClass: isMe(loginOf(id)) ? 'wb-me' : undefined
		}))
	);

	// the field changes one member at a time; the list of the team follows the server
	function change(ids: string[], next: string[]) {
		const added = next.find((id) => !ids.includes(id));
		if (added) onadd(added);
		else onremove(ids.find((id) => !next.includes(id))!);
	}
</script>

<Drawer bind:open={() => !!team, (v) => !v && onclose()} resizable snapPoints={[480, 720]} width={480} title={m.teams_title()}>
	{#if shown.value}
		{@const team = shown.value}
		<!-- a member pick saves at once: the focus of the opening drawer starts on nothing here -->
		<div data-acts>
			<!-- Escape cancels the edit only: stop it before it reaches the drawer's window listener -->
			<div class="head" role="presentation" onkeydown={(e) => e.key === 'Escape' && e.stopPropagation()}>
				<InlineEdit variant="title" value={team.name} onsave={onrename} />
			</div>
			<FilledMultiSelect label={m.members_title()} {options} bind:value={() => team.memberUserIds, (next) => change(team.memberUserIds, next)} />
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
</style>
