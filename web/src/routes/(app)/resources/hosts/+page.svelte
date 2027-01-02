<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { timestampDate } from '@bufbuild/protobuf/wkt';
	import { Badge, Button, EmptyState, Modal, Skeleton, Table, Tabs, toast } from '#lib/ui/index.js';
	import { hosts, resources } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { fmt } from '#lib/format.js';
	import { certExpiresSoon, hostTabs } from '#lib/hosts/hosts.js';
	import type { Host } from '#lib/gen/werbot/v1/host_pb.js';
	import Ago from '#lib/Ago.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import FrozenNote from '#lib/orgdata/FrozenNote.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { m } from '#lib/paraglide/messages.js';

	let list = $state<Host[]>([]);
	// resource names by id, for the registered resource of a host
	let names = $state<Record<string, string>>({});
	let loaded = $state(false);
	let failed = $state(false);
	let revoking = $state<Host | null>(null);
	let menuOpen = $state('');

	async function load() {
		try {
			const [h, r] = await Promise.all([hosts.listHosts({}), resources.listResources({})]);
			list = h.hosts;
			names = Object.fromEntries(r.resources.map((x) => [x.id, x.name]));
			failed = false;
			loaded = true;
		} catch (e) {
			failed = true;
			failToast(e);
		}
	}

	async function revoke() {
		const h = revoking;
		if (!h) return;
		try {
			await hosts.revokeHost({ id: h.id });
			revoking = null;
			toast({ tone: 'success', text: m.hosts_revoked() });
			await load();
		} catch (e) {
			failToast(e); // the confirm stays open for a retry
		}
	}

	const soon = (h: Host) => !h.revokedAt && !!h.certExpiresAt && certExpiresSoon(timestampDate(h.certExpiresAt), new Date());
	const toTokens = () => goto('/resources/hosts/tokens');

	onMount(load);
</script>

<PageHeader title={m.hosts_title()} count={loaded ? list.length : undefined}>
	{#snippet tabs()}
		<Tabs options={hostTabs()} value="hosts" />
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={6} />
	{:else if list.length === 0}
		<EmptyState icon="security_ip" title={m.hosts_empty()}>
			{#snippet actions()}
				<Button variant="solid" size={40} iconLeft="key" onclick={toTokens}>{m.hosts_tokens_link()}</Button>
			{/snippet}
		</EmptyState>
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.hosts_col_hostname()}</th>
				<th>{m.hosts_col_fingerprint()}</th>
				<th>{m.hosts_col_expires()}</th>
				<th>{m.hosts_col_generation()}</th>
				<th>{m.hosts_col_resource()}</th>
				<th></th>
			{/snippet}
			{#each list as h (h.id)}
				<tr>
					<td>
						<CellLead icon="security_ip">
							{h.hostname}
							{#snippet sub()}{h.principals.join(', ')}{/snippet}
						</CellLead>
					</td>
					<td class="muted mono" title={h.hostKeyFingerprint}>{h.hostKeyFingerprint}</td>
					<td class="muted">
						{fmt(h.certExpiresAt)}
						{#if soon(h)}<Badge tone="alert">{m.hosts_expires_soon()}</Badge>{/if}
						<div class="sub">{m.hosts_col_renewed()} <Ago ts={h.lastRenewedAt} /></div>
					</td>
					<td class="muted">
						{h.caGeneration}
						{#if h.renewPending && !h.revokedAt}<Badge tone="ghost">{m.hosts_renew_pending()}</Badge>{/if}
					</td>
					<td class="wrap">{#if names[h.resourceId]}<a class="link" href={`/resources/${h.resourceId}`}>{names[h.resourceId]}</a>{:else}—{/if}</td>
					<td class="more">
						{#if h.revokedAt}
							<Badge tone="alert">{m.hosts_revoked()}</Badge>
						{:else}
							<RowMenu label={m.hosts_revoke()} onselect={() => (revoking = h)} bind:open={() => menuOpen === h.id, (v) => (menuOpen = v ? h.id : '')} />
						{/if}
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
</PageBody>

<Modal open={revoking !== null} onclose={() => (revoking = null)} title={m.hosts_revoke()}>
	<p>{m.hosts_revoke_confirm({ hostname: revoking?.hostname ?? '' })}</p>
	<FrozenNote />
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (revoking = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={revoke}>{m.hosts_revoke()}</Button>
	{/snippet}
</Modal>

<style>
	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	/* the full fingerprint stays in the title */
	.mono {
		max-width: 160px;
		overflow: hidden;
		text-overflow: ellipsis;
		font-family: var(--miso-font-mono, monospace);
	}

	.sub {
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.link {
		font-weight: 600;
		color: var(--miso-txt-link);
		text-decoration: none;
	}

	.more {
		text-align: right;
	}
</style>
