<script lang="ts">
	import { goto, invalidateAll } from '$app/navigation';
	import { page } from '$app/state';
	import { Button, EmptyState, Label, MenuItem, Modal, Skeleton, Table, toast, type IconName } from '#lib/ui/index.js';
	import { instance } from '#lib/api.js';
	import { failToast, refusal, serverText } from '#lib/errors.js';
	import type { InstanceOrganization } from '#lib/gen/werbot/v1/instance_pb.js';
	import CellLead from '#lib/CellLead.svelte';
	import FormField from '#lib/FormField.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import Pager from '#lib/Pager.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { fmtDay } from '#lib/format.js';
	import { orgActions, stateLabel, type OrgAction } from '#lib/orgdata/lifecycle.js';
	import OrgName from '#lib/orgdata/OrgName.svelte';
	import RowMenu from '#lib/RowMenu.svelte';
	import { PAGE_SIZE, pageHref, pageParam } from '#lib/pager.js';
	import { m } from '#lib/paraglide/messages.js';

	const actions: Record<OrgAction, { label: () => string; icon: IconName; confirm: () => string; done: () => string; run: (orgId: string) => Promise<unknown> }> = {
		suspend: {
			label: m.instance_orgs_suspend,
			icon: 'timer-pause',
			confirm: m.instance_orgs_suspend_confirm,
			done: m.instance_orgs_suspended,
			run: (orgId) => instance.suspendOrganization({ orgId })
		},
		resume: {
			label: m.instance_orgs_resume,
			icon: 'timer-play',
			confirm: m.instance_orgs_resume_confirm,
			done: m.instance_orgs_resumed,
			run: (orgId) => instance.resumeOrganization({ orgId })
		},
		delete: {
			label: m.instance_orgs_delete,
			icon: 'trash',
			confirm: m.instance_orgs_delete_confirm,
			done: m.instance_orgs_deleted,
			run: (orgId) => instance.deleteOrganization({ orgId })
		}
	};

	let list = $state<InstanceOrganization[]>([]);
	let next = $state(0);
	let loaded = $state(false);
	let failed = $state(false);
	// Retry and a new organization bump it to re-run the load effect
	let attempt = $state(0);
	let creating = $state(false);
	let name = $state('');
	let ownerEmail = $state('');
	let menuOpen = $state('');
	let asking = $state<{ action: OrgAction; org: InstanceOrganization }>();
	let busy = $state(false);
	const pageNo = $derived(pageParam(page.url));

	$effect(() => {
		void attempt;
		let stale = false;
		instance.listOrganizations({ page: pageNo, pageSize: PAGE_SIZE }).then(
			(r) => {
				if (stale) return;
				({ organizations: list, nextPage: next } = r);
				// a page past the last (a stale link) falls back to the first
				if (list.length === 0 && pageNo > 1) goto(pageHref(page.url, 1), { replace: true, reset: false });
				failed = false;
				loaded = true;
			},
			(e) => {
				if (stale) return;
				failed = true;
				failToast(e);
			}
		);
		return () => (stale = true);
	});

	async function act() {
		if (!asking) return;
		const { action, org } = asking;
		busy = true;
		try {
			await actions[action].run(org.id);
			toast({ tone: 'success', text: actions[action].done() });
			asking = undefined;
			const own = org.id === page.data.session.organization?.id;
			// a suspension and a deletion end every sign-in to the organization, this one too when it is the admin's own
			if (own && action !== 'resume') await goto('/login');
			else {
				attempt++;
				// the banner reads the state from the session
				if (own) await invalidateAll();
			}
		} catch (e) {
			failToast(refusal(e));
		}
		busy = false;
	}

	async function create(e: SubmitEvent) {
		e.preventDefault();
		try {
			await instance.createOrganization({ name: name.trim(), ownerEmail: ownerEmail.trim() });
			toast({ tone: 'success', text: m.instance_orgs_created() });
			creating = false;
			name = ownerEmail = '';
			attempt++;
		} catch (err) {
			failToast(refusal(serverText(err)));
		}
	}
</script>

{#snippet createButton()}
	<Button variant="solid" size={40} iconLeft="plus" onclick={() => (creating = true)}>{m.instance_orgs_create()}</Button>
{/snippet}

<PageHeader title={m.instance_orgs_title()}>
	{#snippet toolbar()}{@render createButton()}{/snippet}
</PageHeader>
<PageBody flush>
	{#if failed}
		<LoadFailed onretry={() => attempt++} />
	{:else if !loaded}
		<Skeleton variant="text" lines={6} />
	{:else if list.length === 0}
		<EmptyState icon="office" title={m.instance_orgs_empty()} />
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.field_name()}</th>
				<th>{m.instance_orgs_state()}</th>
				<th class="num">{m.instance_orgs_members()}</th>
				<th class="num">{m.instance_orgs_active()}</th>
				<th>{m.instance_orgs_created_at()}</th>
				<th></th>
			{/snippet}
			{#each list as o (o.id)}
				<tr>
					<td>
						<CellLead icon="office">
							<span class="name">{o.name}</span>
							{#snippet sub()}<span class="id">{o.id}</span>{/snippet}
						</CellLead>
					</td>
					<td><Label variant="soft">{stateLabel(o.state)}</Label></td>
					<td class="num">{o.members}</td>
					<td class="num">{o.active30d}</td>
					<td class="muted">{fmtDay(o.createdAt)}</td>
					<td class="more">
						{#if orgActions(o.state).length}
							<RowMenu bind:open={() => menuOpen === o.id, (v) => (menuOpen = v ? o.id : '')}>
								{#snippet items(close)}
									{#each orgActions(o.state) as action (action)}
										<MenuItem icon={actions[action].icon} danger={action === 'delete'} onclick={() => (close(), (asking = { action, org: o }))}>
											{actions[action].label()}
										</MenuItem>
									{/each}
								{/snippet}
							</RowMenu>
						{/if}
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
	<Pager {next} />
</PageBody>

<Modal open={!!asking} onclose={() => (asking = undefined)} title={asking && actions[asking.action].label()}>
	{#if asking}
		<OrgName name={asking.org.name} />
		<p>{actions[asking.action].confirm()}</p>
	{/if}
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (asking = undefined)}>{m.common_cancel()}</Button>
		<Button size={40} scheme={asking?.action === 'resume' ? undefined : 'w'} variant="solid" disabled={busy} onclick={act}>
			{asking && actions[asking.action].label()}
		</Button>
	{/snippet}
</Modal>

<Modal bind:open={creating} title={m.instance_orgs_create()} width={480}>
	<form id="create-org" onsubmit={create}>
		<FormField label={m.org_create_name()} maxlength={128} bind:value={name} required />
		<FormField type="email" label={m.instance_orgs_owner_email()} hint={m.instance_orgs_owner_hint()} maxlength={254} bind:value={ownerEmail} required />
	</form>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (creating = false)}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="create-org" variant="solid">{m.instance_orgs_create()}</Button>
	{/snippet}
</Modal>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.name {
		font-weight: 600;
	}

	.id {
		font-variant-numeric: tabular-nums;
	}

	/* :global(.miso-table) outweighs the Table's left-aligned th */
	:global(.miso-table) .num {
		text-align: right;
		font-variant-numeric: tabular-nums;
	}

	.more {
		text-align: right;
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}
</style>
