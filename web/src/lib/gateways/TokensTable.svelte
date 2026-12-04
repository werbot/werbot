<script lang="ts">
	import { Badge, EmptyState, Table } from '#lib/ui/index.js';
	import type { JoinToken } from '#lib/gen/werbot/v1/gateway_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import Ago from '#lib/Ago.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import { fmt } from '#lib/format.js';
	import { tokenState } from '#lib/join-tokens.js';

	// menu: id of the token whose menu is open; the drawer guard reads it so Escape closes only the menu
	let { tokens, onrevoke, menu = $bindable('') }: { tokens: JoinToken[]; onrevoke: (t: JoinToken) => void; menu?: string } = $props();
</script>

<h3>{m.gateways_tokens_title()}</h3>
{#if tokens.length === 0}
	<EmptyState title={m.gateways_tokens_empty()} />
{:else}
	<Table>
		{#snippet header()}
			<th>{m.gateways_token_col_uses()}</th>
			<th>{m.gateways_token_col_expires()}</th>
			<th></th>
			<th></th>
		{/snippet}
		{#each tokens as t (t.id)}
			{@const state = tokenState(t)}
			<tr>
				<td>
					<CellLead icon="key">
						{m.gateways_token_uses({ uses: t.uses, max_uses: t.maxUses })}
						{#snippet sub()}<Ago ts={t.createdAt} />{/snippet}
					</CellLead>
				</td>
				<td class="muted">{fmt(t.expiresAt)}</td>
				<td>
					{#if state === 'revoked'}
						<Badge tone="alert">{m.gateways_token_revoked()}</Badge>
					{:else if state === 'expired'}
						<Badge tone="ghost">{m.gateways_token_expired()}</Badge>
					{:else if state === 'used'}
						<Badge tone="ghost">{m.gateways_token_used_up()}</Badge>
					{/if}
				</td>
				<td class="more">
					<!-- a token that no longer works has nothing to revoke -->
					{#if state === 'active'}
						<RowMenu label={m.gateways_token_revoke()} onselect={() => onrevoke(t)} bind:open={() => menu === t.id, (v) => (menu = v ? t.id : '')} />
					{/if}
				</td>
			</tr>
		{/each}
	</Table>
{/if}

<style>
	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	.more {
		text-align: right;
	}
</style>
