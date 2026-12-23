<script lang="ts">
	import { onMount } from 'svelte';
	import { Badge, Button, EmptyState, Label, Modal, Skeleton, Table, Tabs, toast } from '#lib/ui/index.js';
	import { hosts } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { fmt } from '#lib/format.js';
	import { tokenState } from '#lib/join-tokens.js';
	import type { HostJoinToken } from '#lib/gen/werbot/v1/host_pb.js';
	import Ago from '#lib/Ago.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import FrozenNote from '#lib/orgdata/FrozenNote.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import { hostTabs } from '#lib/hosts/hosts.js';
	import TokenDialog from '#lib/hosts/TokenDialog.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let list = $state<HostJoinToken[]>([]);
	let loaded = $state(false);
	let failed = $state(false);
	let creating = $state(false);
	let revoking = $state<HostJoinToken | null>(null);
	let menuOpen = $state('');

	async function load() {
		try {
			({ tokens: list } = await hosts.listJoinTokens({}));
			failed = false;
			loaded = true;
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	async function revoke() {
		const t = revoking;
		if (!t) return;
		try {
			await hosts.revokeJoinToken({ id: t.id });
			revoking = null;
			toast({ tone: 'success', text: m.host_tokens_revoked() });
			await load();
		} catch (e) {
			failToast(e);
		}
	}


	onMount(load);
</script>

<PageHeader title={m.hosts_title()} count={loaded ? list.length : undefined}>
	{#snippet toolbar()}
		{#if list.length > 0}
			<Button variant="solid" size={40} iconLeft="plus" onclick={() => (creating = true)}>{m.host_tokens_create()}</Button>
		{/if}
	{/snippet}
	{#snippet tabs()}
		<Tabs options={hostTabs()} value="tokens" />
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={6} />
	{:else if list.length === 0}
		<EmptyState icon="key" title={m.host_tokens_empty()}>
			{#snippet actions()}
				<Button variant="solid" size={40} iconLeft="plus" onclick={() => (creating = true)}>{m.host_tokens_create()}</Button>
			{/snippet}
		</EmptyState>
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.host_tokens_name()}</th>
				<th>{m.host_tokens_col_uses()}</th>
				<th>{m.host_tokens_col_expires()}</th>
				<th></th>
			{/snippet}
			{#each list as t (t.id)}
				{@const state = tokenState(t)}
				<tr>
					<td>
						<CellLead icon="key">
							{t.name}
							{#snippet sub()}
								{#each Object.entries(t.labels) as [k, v] (k)}<Label variant="soft" size={16}>{k}={v}</Label>{:else}<Ago ts={t.createdAt} />{/each}
							{/snippet}
						</CellLead>
					</td>
					<td class="muted">
						{t.maxUses ? m.host_tokens_uses({ uses: t.uses, max_uses: t.maxUses }) : m.host_tokens_uses_unlimited({ uses: t.uses })}
					</td>
					<td class="muted">{fmt(t.expiresAt)}</td>
					<td class="more">
						<!-- a token that no longer works has nothing to revoke -->
						{#if state === 'revoked'}
							<Badge tone="alert">{m.host_tokens_revoked()}</Badge>
						{:else if state === 'expired'}
							<Badge tone="ghost">{m.host_tokens_expired()}</Badge>
						{:else if state === 'used'}
							<Badge tone="ghost">{m.host_tokens_used_up()}</Badge>
						{:else}
							<RowMenu label={m.host_tokens_revoke()} onselect={() => (revoking = t)} bind:open={() => menuOpen === t.id, (v) => (menuOpen = v ? t.id : '')} />
						{/if}
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
</PageBody>

<!-- mounted per opening: the token of the last creation never shows again -->
{#if creating}
	<TokenDialog bind:open={creating} oncreated={load} />
{/if}

<Modal open={revoking !== null} onclose={() => (revoking = null)} title={m.host_tokens_revoke()}>
	<p>{m.host_tokens_revoke_confirm({ name: revoking?.name ?? '' })}</p>
	<FrozenNote />
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (revoking = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={revoke}>{m.host_tokens_revoke()}</Button>
	{/snippet}
</Modal>

<style>
	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	.more {
		text-align: right;
	}
</style>
