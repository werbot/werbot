<script lang="ts">
	import { Button, EmptyState } from '#lib/ui/index.js';
	import { failToast, refusal } from '#lib/errors.js';
	import { blockedActions } from '#lib/ext/blocked.js';
	import { roleName } from '#lib/features.js';
	import { m } from '#lib/paraglide/messages.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();

	let busy = $state(false);
	const offered = $derived(blockedActions.map((a) => a(data.features, roleName(data.session.role))).filter((a) => a !== null));

	async function act(run: () => Promise<unknown>) {
		busy = true;
		try {
			await run();
		} catch (e) {
			failToast(refusal(e));
		}
		busy = false;
	}
</script>

<PageHeader title={m.blocked_title()} />
<PageBody>
	<EmptyState icon="lock">
		<p>{m.blocked_text()}</p>
		<p>{m.blocked_other()}</p>
		{#snippet actions()}
			{#each offered as action, i (i)}
				<Button size={40} variant="solid" disabled={busy} onclick={() => act(action.run)}>{action.label()}</Button>
			{/each}
		{/snippet}
	</EmptyState>
</PageBody>

<style>
	p {
		margin: 0 0 var(--miso-sp-08);
	}
</style>
