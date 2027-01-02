<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { activeTab, tabLinks } from '#lib/tabs.js';
	import { timestampDate } from '@bufbuild/protobuf/wkt';
	import { Badge, Button, Chip, EmptyState, Modal, Skeleton, Table, Tabs, FilledField, Tooltip, toast, type SelectOption } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import { members, teams as teamsApi } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { Role } from '#lib/gen/werbot/v1/user_pb.js';
	import type { Invite, Member } from '#lib/gen/werbot/v1/member_pb.js';
	import type { Team } from '#lib/gen/werbot/v1/team_pb.js';
	import MemberDrawer from '#lib/members/MemberDrawer.svelte';
	import RoleLabel from '#lib/members/RoleLabel.svelte';
	import { memberStatus, supportUntil } from '#lib/members/status.js';
	import RowMenu from '#lib/RowMenu.svelte';
	import Ago from '#lib/Ago.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import FrozenNote from '#lib/orgdata/FrozenNote.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { getLocale } from '#lib/paraglide/runtime.js';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();

	const roleLabels = { [Role.OWNER]: m.role_owner, [Role.ADMIN]: m.role_admin, [Role.MEMBER]: m.role_member };
	// Only an owner may grant the owner role.
	let roleOptions = $derived(
		([Role.OWNER, Role.ADMIN, Role.MEMBER] as const)
			.filter((role) => role !== Role.OWNER || data.session.role === Role.OWNER)
			.map((role): SelectOption => ({ value: String(role), label: roleLabels[role]() }))
	);

	let list = $state<Member[]>([]);
	let invites = $state<Invite[]>([]);
	let teams = $state<Team[]>([]);
	let loaded = $state(false);
	let selected = $state('');
	let menuOpen = $state('');
	let failed = $state(false);
	let inviting = $state(false);
	let inviteEmail = $state('');
	let inviteRole = $state(String(Role.MEMBER));
	let removing = $state<Member | null>(null);
	let reactivating = $state<Member | null>(null);

	const date = (ts?: Parameters<typeof timestampDate>[0]) => (ts ? timestampDate(ts).toLocaleDateString(getLocale()) : '');

	async function refresh() {
		const [res, teamsRes] = await Promise.all([members.listMembers({}), teamsApi.listTeams({}).catch(() => ({ teams: [] as Team[] }))]);
		({ members: list, invites } = res);
		({ teams } = teamsRes);
		loaded = true;
	}

	// a failed load toasts and swaps the list for LoadFailed until a reload succeeds
	const load = () => refresh().then(() => (failed = false), (e) => ((failed = true), failToast(e)));

	async function run(action: () => Promise<unknown>, message = m.common_saved()) {
		try {
			await action();
			toast({ tone: 'success', text: message });
		} catch (e) {
			failToast(e);
			await refresh().catch(() => {});
			return false;
		}
		await load();
		return true;
	}

	// Only an owner may change or remove an owner.
	const locked = (member: Member) => member.role === Role.OWNER && data.session.role !== Role.OWNER;

	async function invite(e: SubmitEvent) {
		e.preventDefault();
		if (await run(() => members.inviteMember({ email: inviteEmail, role: Number(inviteRole) }), m.members_invite_sent())) {
			inviting = false;
			inviteEmail = '';
		}
	}

	async function remove() {
		const member = removing;
		removing = null;
		if (member?.user) await run(() => members.removeMember({ userId: member.user!.id }), m.common_deleted());
	}

	async function reactivate() {
		const member = reactivating;
		reactivating = null;
		if (member?.user) await run(() => members.reactivateMember({ userId: member.user!.id }));
	}

	const setRole = (member: Member, role: number) => run(() => members.updateMemberRole({ userId: member.user!.id, role }));
	const current = $derived(list.find((x) => x.user?.id === selected) ?? null);
	const tabOptions = $derived([
		{ value: 'members', label: m.members_title(), count: list.length },
		{ value: 'invites', label: m.members_invites_title(), count: invites.length }
	]);
	const tab = $derived(activeTab(page.url, tabOptions));

	// the open member vanished from a refetch (removed): close the drawer
	$effect(() => {
		if (loaded && selected && !current) selected = '';
	});

	onMount(load);
</script>

<PageHeader title={m.members_title()}>
	{#snippet toolbar()}
		<Button variant="solid" size={40} iconLeft="plus" onclick={() => (inviting = true)}>{m.members_invite()}</Button>
	{/snippet}
	{#snippet tabs()}
		<Tabs options={tabLinks('/people/members', tabOptions)} value={tab} />
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={6} />
	{:else if tab === 'members'}
		<Table>
			{#snippet header()}
				<th>{m.field_name()}</th>
				<th>{m.field_login()}</th>
				<th>{m.members_role()}</th>
				<th>{m.members_joined()}</th>
				<th></th>
			{/snippet}
			{#each list as member (member.user?.id)}
				{@const status = memberStatus(member)}
				{@const until = supportUntil(member, page.data.session)}
				<tr>
					<td>
						<CellLead icon="person" avatar={member.user?.login}>
							<button class="row-name" onclick={() => (selected = member.user?.id ?? '')}>{member.user?.name}</button>
							{#snippet sub()}{member.user?.email}{/snippet}
						</CellLead>
					</td>
					<td class="muted">{member.user?.login}</td>
					<td>
						<span class="role">
							<RoleLabel role={member.role} />
							{#if until}<Badge tone="upcoming">{until}</Badge>{/if}
							{#if status.removing}
								<Chip size={20}>{m.members_status_removing()}</Chip>
							{:else if status.disabled}
								<Tooltip text={m.members_disabled_reason({ reason: status.reason })}><Chip size={20}>{m.members_status_disabled()}</Chip></Tooltip>
							{/if}
						</span>
					</td>
					<td class="muted"><Ago ts={member.joinedAt} /></td>
					<td class="more">
						<RowMenu
							label={m.members_remove()}
							disabled={locked(member)}
							onselect={() => (removing = member)}
							onedit={() => (selected = member.user?.id ?? '')}
							bind:open={() => menuOpen === member.user?.id, (v) => (menuOpen = v ? (member.user?.id ?? '') : '')}
						/>
					</td>
				</tr>
			{/each}
		</Table>
	{:else if invites.length === 0}
		<EmptyState icon="people" title={m.members_invites_empty()} />
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.field_email()}</th>
				<th>{m.members_role()}</th>
				<th>{m.members_invite_expires()}</th>
			{/snippet}
			{#each invites as item (item.email)}
				<tr>
					<td>
						<CellLead icon="mail_invite">{item.email}</CellLead>
					</td>
					<td><RoleLabel role={item.role} /></td>
					<td class="muted">{date(item.expiresAt)}</td>
				</tr>
			{/each}
		</Table>
	{/if}
</PageBody>

<!-- Escape reaches the drawer too: ignore it while a confirm or a menu is open -->
<MemberDrawer
	member={current}
	{teams}
	locked={current ? locked(current) : false}
	{roleOptions}
	joined={current ? date(current.joinedAt) : ''}
	onremove={() => (removing = current)}
	onreactivate={() => (reactivating = current)}
	onrole={(role) => current && setRole(current, role)}
	onclose={() => !removing && !reactivating && !menuOpen && (selected = '')}
/>

<Modal bind:open={inviting} title={m.members_invite()} width={480}>
	<form id="invite" onsubmit={invite}>
		<FilledField type="email" label={m.field_email()} bind:value={inviteEmail} required />
		<FilledSelect label={m.members_role()} options={roleOptions} bind:value={inviteRole} />
	</form>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (inviting = false)}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="invite" variant="solid">{m.members_invite_submit()}</Button>
	{/snippet}
</Modal>

<Modal open={removing !== null} onclose={() => (removing = null)} title={m.members_remove()}>
	<p>{m.members_remove_confirm()}</p>
	<FrozenNote />
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (removing = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{m.members_remove()}</Button>
	{/snippet}
</Modal>

<Modal open={reactivating !== null} onclose={() => (reactivating = null)} title={m.members_reactivate()}>
	<p>{m.members_reactivate_confirm()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (reactivating = null)}>{m.common_cancel()}</Button>
		<Button size={40} variant="solid" onclick={reactivate}>{m.members_reactivate()}</Button>
	{/snippet}
</Modal>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	.more {
		text-align: right;
	}

	.role {
		display: inline-flex;
		align-items: center;
		gap: var(--miso-sp-08);
	}
</style>
