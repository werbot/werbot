<script lang="ts">
	import { onMount } from 'svelte';
	import { Badge, Button, EmptyState, MenuItem, Modal, Skeleton, Table, toast } from '#lib/ui/index.js';
	import { organizations } from '#lib/api.js';
	import { failToast, refusal, serverText } from '#lib/errors.js';
	import type { OrgDomain } from '#lib/gen/werbot/v1/organization_pb.js';
	import Ago from '#lib/Ago.svelte';
	import CellLead from '#lib/CellLead.svelte';
	import FormField from '#lib/FormField.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import TxtRecordModal from '#lib/orgdomains/TxtRecordModal.svelte';
	import { domainStatus } from '#lib/orgdomains/domains.js';
	import { m } from '#lib/paraglide/messages.js';

	let list = $state<OrgDomain[]>([]);
	let loaded = $state(false);
	let failed = $state(false);
	let menuOpen = $state('');
	let adding = $state(false);
	let name = $state('');
	// the domain whose TXT record is shown, and the one to delete
	let record = $state<OrgDomain | null>(null);
	let removing = $state<OrgDomain | null>(null);

	async function refresh() {
		list = (await organizations.listDomains({})).domains;
		loaded = true;
	}

	// a failed load toasts and swaps the list for LoadFailed until a reload succeeds
	const load = () => refresh().then(() => (failed = false), (e) => ((failed = true), failToast(e)));

	// the server's refusals name the problem ("TXT record not found: …", "domain limit reached (20)")
	async function run(action: () => Promise<unknown>, message: string) {
		try {
			await action();
			toast({ tone: 'success', text: message });
			return true;
		} catch (e) {
			failToast(refusal(serverText(e)));
			return false;
		} finally {
			await load();
		}
	}

	async function add(e: SubmitEvent) {
		e.preventDefault();
		try {
			const res = await organizations.addDomain({ domain: name.trim() });
			adding = false;
			name = '';
			record = res.domain ?? null;
		} catch (err) {
			failToast(refusal(serverText(err)));
		}
		await load();
	}

	async function verify(d: OrgDomain) {
		if (await run(() => organizations.verifyDomain({ id: d.id }), m.domains_verified())) record = null;
	}

	async function remove() {
		const d = removing;
		removing = null;
		if (d) await run(() => organizations.deleteDomain({ id: d.id }), m.common_deleted());
	}

	onMount(load);
</script>

{#snippet addButton()}
	<Button variant="solid" size={40} iconLeft="plus" onclick={() => (adding = true)}>{m.domains_add()}</Button>
{/snippet}

<PageHeader title={m.domains_title()} count={loaded ? list.length : undefined}>
	{#snippet toolbar()}
		{#if list.length > 0}{@render addButton()}{/if}
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !loaded}
		<Skeleton variant="text" lines={4} />
	{:else if list.length === 0}
		<EmptyState icon="globe" title={m.domains_empty()}>
			{m.domains_intro()}
			{#snippet actions()}{@render addButton()}{/snippet}
		</EmptyState>
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.domains_domain()}</th>
				<th>{m.domains_status()}</th>
				<th>{m.domains_added()}</th>
				<th></th>
			{/snippet}
			{#each list as d (d.id)}
				{@const status = domainStatus(d)}
				<tr>
					<td>
						<CellLead icon="at_sign">
							<button class="row-name" onclick={() => (record = d)}>{d.domain}</button>
						</CellLead>
					</td>
					<td>
						<span class="status">
							<Badge tone={status.tone}>{status.label}</Badge>
							<span class="muted">{status.detail}</span>
						</span>
					</td>
					<td class="muted"><Ago ts={d.createdAt} /></td>
					<td class="more">
						<RowMenu bind:open={() => menuOpen === d.id, (v) => (menuOpen = v ? d.id : '')}>
							{#snippet items(close)}
								<MenuItem icon="content_copy" onclick={() => (close(), (record = d))}>{m.domains_record_show()}</MenuItem>
								<MenuItem icon="check_circle" onclick={() => (close(), verify(d))}>{m.domains_verify()}</MenuItem>
								<MenuItem icon="trash" danger onclick={() => (close(), (removing = d))}>{m.domains_delete()}</MenuItem>
							{/snippet}
						</RowMenu>
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
</PageBody>

<Modal bind:open={adding} title={m.domains_add()} width={480}>
	<form id="add-domain" onsubmit={add}>
		<FormField label={m.domains_domain()} hint={m.domains_domain_hint()} maxlength={253} bind:value={name} required />
	</form>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (adding = false)}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="add-domain" variant="solid">{m.domains_add()}</Button>
	{/snippet}
</Modal>

<TxtRecordModal domain={record} onverify={verify} onclose={() => (record = null)} />

<Modal open={removing !== null} onclose={() => (removing = null)} title={m.domains_delete()}>
	<p>{m.domains_delete_confirm({ domain: removing?.domain ?? '' })}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (removing = null)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{m.domains_delete()}</Button>
	{/snippet}
</Modal>

<style>
	.status {
		display: inline-flex;
		align-items: center;
		gap: var(--miso-sp-08);
		white-space: nowrap;
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	.more {
		text-align: right;
	}
</style>
