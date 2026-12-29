<script lang="ts">
	import { invalidateAll } from '$app/navigation';
	import { timestampDate } from '@bufbuild/protobuf/wkt';
	import { Banner, Button, toast } from '#lib/ui/index.js';
	import { organizations } from '#lib/api.js';
	import { failToast, refusal } from '#lib/errors.js';
	import { roleName } from '#lib/features.js';
	import type { GetSessionResponse } from '#lib/gen/werbot/v1/auth_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { canRestore, pendingBanner } from './lifecycle.js';

	let { session }: { session: GetSessionResponse } = $props();

	let busy = $state(false);
	const orgState = $derived(session.organizationState);
	const purgeAfter = $derived(session.organizationPurgeAfter && timestampDate(session.organizationPurgeAfter));

	async function restore() {
		busy = true;
		try {
			await organizations.restoreOrganization({});
			toast({ tone: 'success', text: m.banner_org_restored() });
			await invalidateAll();
		} catch (e) {
			failToast(refusal(e));
		}
		busy = false;
	}
</script>

{#if orgState === 'suspended'}
	<Banner tone="warning">{m.banner_org_suspended()}</Banner>
{:else if orgState === 'blocked'}
	<Banner tone="alert">{m.error_org_blocked()}</Banner>
{:else if orgState === 'pending_deletion'}
	<Banner tone="alert">
		<span class="row">
			{pendingBanner(purgeAfter, new Date())}
			{#if canRestore(orgState, roleName(session.role))}
				<Button size={40} variant="solid" disabled={busy} onclick={restore}>{m.banner_org_restore()}</Button>
			{/if}
		</span>
	</Banner>
{/if}

<style>
	.row {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: var(--miso-sp-12);
	}
</style>
