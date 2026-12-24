<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { Badge, Banner, Button, EmptyState, Modal, SettingsCard, Skeleton, Table, Tabs, type TabOption } from '#lib/ui/index.js';
	import CellLead from '#lib/CellLead.svelte';
	import { formatDuration } from '#lib/duration.js';
	import { fmt } from '#lib/format.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import RoleLabel from '#lib/members/RoleLabel.svelte';
	import OptionCards from '#lib/OptionCards.svelte';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import { requester, requestTime, statusName, statusTone, tabOf, timeLabel, type SupportTab } from '#lib/support-access.js';
	import RequestWindow from '#lib/supportaccess/RequestWindow.svelte';
	import { SupportAccessPage } from '#lib/supportaccess/page.svelte.js';
	import { activeTab, tabLinks } from '#lib/tabs.js';
	import { m } from '#lib/paraglide/messages.js';

	const model = new SupportAccessPage();

	const choices = [
		{ value: 'allowed', label: m.support_access_emergency_allowed() },
		{ value: 'disabled', label: m.support_access_emergency_disabled() }
	];

	// the email link /settings/support-access?id=<id> marks that request
	const selected = $derived(page.url.searchParams.get('id') ?? '');
	const count = (tab: SupportTab) => model.requests.filter((r) => tabOf(r.status) === tab).length;
	const tabOptions = $derived<TabOption[]>([
		{ value: 'pending', label: m.support_access_pending(), count: count('pending') },
		{ value: 'active', label: m.support_access_active(), count: count('active') },
		{ value: 'history', label: m.support_access_history() }
	]);
	// without ?tab= the email link opens the tab of its request
	const tab = $derived(
		(page.url.searchParams.has('tab')
			? activeTab(page.url, tabOptions)
			: tabOf(model.requests.find((r) => r.id === selected)?.status ?? 'pending')) as SupportTab
	);
	const rows = $derived(model.requests.filter((r) => tabOf(r.status) === tab));

	onMount(model.load);
</script>

<PageHeader title={m.support_access_title()}>
	{#snippet toolbar()}
		{#if model.loaded && !model.failed && model.owner}
			<Button size={40} type="submit" form="support-emergency" variant="solid" disabled={model.busy || model.emergency === model.saved}>{m.settings_save()}</Button>
		{/if}
	{/snippet}
	{#snippet tabs()}
		{#if model.manager}<Tabs options={tabLinks('/settings/support-access', tabOptions)} value={tab} />{/if}
	{/snippet}
</PageHeader>
<PageBody flush>
	{#if !model.manager}
		<Banner tone="info">{m.support_access_admins_only()}</Banner>
	{:else if model.failed}
		<LoadFailed onretry={model.load} />
	{:else if !model.loaded}
		<Skeleton variant="text" lines={6} />
	{:else}
		<SettingsCard icon="support" title={m.support_access_emergency_setting()}>
			<form id="support-emergency" onsubmit={model.saveEmergency}>
				<fieldset class="miso-dim-fieldset" disabled={!model.owner} aria-label={m.support_access_emergency_setting()}>
					<OptionCards name="support-emergency" options={choices} bind:value={model.emergency} />
				</fieldset>
			</form>
		</SettingsCard>
		{#if rows.length === 0}
			<EmptyState icon="support" title={m.support_access_empty()} />
		{:else}
			<Table>
				{#snippet header()}
					<th>{m.requests_requester()}</th>
					<th>{m.requests_reason()}</th>
					<th>{m.members_role()}</th>
					<th>{m.requests_duration()}</th>
					<th>{m.requests_status()}</th>
					<th>{timeLabel(tab)}</th>
					<th></th>
				{/snippet}
				{#each rows as r (r.id)}
					{@const who = requester(r.requesterName)}
					<tr aria-selected={r.id === selected}>
						<td>
							<div class="who">
								<CellLead icon="person">
									<button class="row-name" class:login={!who.name} title={r.requesterName} onclick={() => model.open(r)}><bdi>{who.name || who.login}</bdi></button>
									{#snippet sub()}
										{#if who.name}<bdi class="login">{who.login}</bdi>{/if}
										{#if r.requesterEmail}<span class="email" title={r.requesterEmail}>{r.requesterEmail}</span>{/if}
									{/snippet}
								</CellLead>
							</div>
						</td>
						<td class="reason">
							<span title={r.reason}>{r.reason}</span>
							{#if r.ticket}<span class="muted">{r.ticket}</span>{/if}
						</td>
						<td><RoleLabel role={r.role} /></td>
						<td class="muted">{formatDuration(r.duration)}</td>
						<td>
							<Badge tone={statusTone(r.status)}>{statusName(r.status)}</Badge>
							{#if r.emergency}<Badge tone="alert">{m.support_access_emergency_mark()}</Badge>{/if}
							{#if r.mailFailed}<span class="undelivered">{m.support_access_mail_failed()}</span>{/if}
						</td>
						<td class="muted">{fmt(requestTime(r))}</td>
						<td class="actions">
							{#if model.owner && r.status === 'pending'}
								<Button size={28} variant="solid" disabled={model.busy} onclick={() => model.open(r)}>{m.support_access_approve()}</Button>
								<Button size={28} scheme="g" variant="plain" disabled={model.busy} onclick={() => model.open(r)}>{m.support_access_deny()}</Button>
							{:else if model.owner && r.status === 'active'}
								<Button size={28} scheme="w" variant="plain" disabled={model.busy} onclick={() => (model.revoking = r)}>{m.support_access_revoke()}</Button>
							{/if}
						</td>
					</tr>
				{/each}
			</Table>
		{/if}
	{/if}
</PageBody>

<RequestWindow request={model.shown} canDecide={model.owner} busy={model.busy} onapprove={model.approve} ondeny={model.deny} onclose={() => (model.shown = undefined)} />

<Modal open={!!model.revoking} onclose={() => (model.revoking = undefined)} title={m.support_access_revoke_title()}>
	<p>{m.support_access_revoke_confirm()}</p>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (model.revoking = undefined)}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" disabled={model.busy} onclick={model.revoke}>{m.support_access_revoke()}</Button>
	{/snippet}
</Modal>

<style>
	fieldset {
		margin: 0;
		padding: 0;
		border: 0;
		min-width: 0;
	}

	/* the person who asks writes these lines: they are cut here and never push the buttons out of view */
	.who {
		max-width: 200px;
	}

	.who .row-name {
		max-width: 100%;
		overflow: hidden;
		text-overflow: ellipsis;
	}

	.who .email {
		display: block;
		margin: 0;
		overflow: hidden;
		text-overflow: ellipsis;
	}

	/* the login says who it is: it wraps and is never cut */
	.who .login {
		display: block;
		margin: 0;
		white-space: normal;
		overflow-wrap: anywhere;
		text-align: left;
	}

	.reason {
		max-width: 320px;
	}

	.reason span {
		display: block;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.muted {
		color: var(--miso-txt-secondary);
		white-space: nowrap;
	}

	.undelivered {
		display: block;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-alert-major);
	}

	.actions {
		text-align: right;
		white-space: nowrap;
	}
</style>
