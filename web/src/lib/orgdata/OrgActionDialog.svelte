<script lang="ts" module>
	import type { InstanceOrganization } from '#lib/gen/werbot/v1/instance_pb.js';
	import type { OrgAction } from '#lib/orgdata/lifecycle.js';
	import { instance } from '#lib/api.js';
	import { m } from '#lib/paraglide/messages.js';
	import type { IconName } from '#lib/ui/index.js';

	/** What an instance admin is asked to confirm. */
	export interface Asking {
		action: OrgAction;
		org: InstanceOrganization;
	}

	/** The actions of a row menu; the dialog confirms and runs them. */
	export const actions: Record<OrgAction, { label: () => string; icon: IconName; confirm: () => string; done: () => string; run: (orgId: string) => Promise<unknown> }> = {
		suspend: {
			label: m.instance_orgs_suspend,
			icon: 'timer-pause',
			confirm: m.instance_orgs_suspend_confirm,
			done: m.instance_orgs_suspended,
			run: (orgId) => instance.suspendOrganization({ orgId })
		},
		block: {
			label: m.instance_orgs_block,
			icon: 'lock',
			confirm: m.instance_orgs_block_confirm,
			done: m.instance_orgs_blocked,
			run: (orgId) => instance.suspendOrganization({ orgId, closeReading: true })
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
</script>

<script lang="ts">
	import { goto, invalidateAll } from '$app/navigation';
	import { page } from '$app/state';
	import { failToast, refusal } from '#lib/errors.js';
	import OrgName from '#lib/orgdata/OrgName.svelte';
	import { Button, Modal, toast } from '#lib/ui/index.js';

	// onchanged: the action was done and the page stays, so its list is out of date
	let { asking = $bindable(), onchanged }: { asking?: Asking; onchanged: () => void } = $props();

	let busy = $state(false);

	async function act() {
		if (!asking) return;
		const { action, org } = asking;
		busy = true;
		try {
			await actions[action].run(org.id);
			toast({ tone: 'success', text: actions[action].done() });
			asking = undefined;
			const own = org.id === page.data.session.organization?.id;
			// a suspension, a block and a deletion end every sign-in to the organization, this one too when it is the admin's own
			if (own && action !== 'resume') await goto('/login');
			else {
				onchanged();
				// the banner reads the state from the session
				if (own) await invalidateAll();
			}
		} catch (e) {
			failToast(refusal(e));
		}
		busy = false;
	}
</script>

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
