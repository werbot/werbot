<script lang="ts">
	import { goto } from '$app/navigation';
	import { timestampFromDate } from '@bufbuild/protobuf/wkt';
	import { Button, FilledField, Modal, toast } from '#lib/ui/index.js';
	import { organizations } from '#lib/api.js';
	import { failToast, refusal, serverText } from '#lib/errors.js';
	import { fmtDay } from '#lib/format.js';
	import { m } from '#lib/paraglide/messages.js';
	import { earliestPurge } from './lifecycle.js';
	import OrgName from './OrgName.svelte';

	interface Props {
		open?: boolean;
		/** the organization's name, which the owner types */
		name: string;
		/** the rotation feature is on: passwords it changed go with the data */
		rotation: boolean;
	}

	let { open = $bindable(false), name, rotation }: Props = $props();

	let typed = $state('');
	let busy = $state(false);
	const earliest = fmtDay(timestampFromDate(earliestPurge(new Date())));

	async function remove(e: SubmitEvent) {
		e.preventDefault();
		busy = true;
		try {
			const { purgeAfter } = await organizations.deleteOrganization({ confirmName: typed });
			// the deletion ends every sign-in to the organization, this one too
			toast({ tone: 'success', text: m.orgdata_delete_done({ date: fmtDay(purgeAfter) }) });
			await goto('/login');
		} catch (err) {
			failToast(refusal(serverText(err)));
		}
		busy = false;
	}
</script>

<Modal bind:open title={m.orgdata_delete()} width={640}>
	<form id="delete-org" onsubmit={remove}>
		<ul>
			<li>{m.orgdata_delete_short_date({ date: earliest })}</li>
			<li>{m.orgdata_delete_short_signout()}</li>
			<li>{m.orgdata_delete_short_export()}</li>
			<li>{m.orgdata_delete_short_accounts()}</li>
			{#if rotation}<li>{m.orgdata_delete_short_rotation()}</li>{/if}
		</ul>
		<p>{m.orgdata_delete_short_more()} {m.orgdata_delete_name()}</p>
		<OrgName {name} />
		<FilledField label={m.org_create_name()} bind:value={typed} autocomplete="off" />
	</form>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={() => (open = false)}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="delete-org" scheme="w" variant="solid" disabled={busy || typed !== name}>{m.orgdata_delete()}</Button>
	{/snippet}
</Modal>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	ul,
	p {
		margin: 0;
	}

	ul {
		padding-left: 18px;
	}
</style>
