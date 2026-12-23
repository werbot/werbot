<script lang="ts">
	import { onMount, tick, type Snippet } from 'svelte';
	import { page } from '$app/state';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { Banner, Button, EmptyState, Modal, Skeleton, Table } from '#lib/ui/index.js';
	import { failToast } from '#lib/errors.js';
	import { roleName } from '#lib/features.js';
	import CellLead from '#lib/CellLead.svelte';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import FrozenNote from '#lib/orgdata/FrozenNote.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { leftoverItem, mayAsk } from './leftovers.svelte.js';
	import { readLeftovers, removeLeftover, type Leftover } from './removal.js';

	// The body of a settings page whose function the plan lacks: what is left of it, each with its removal.
	interface Props {
		/** the page's menu item: it says what is left and gives the icon */
		href: string;
		/** the page's title */
		feature: string;
		/** shown when nothing may be asked or the server refuses the question: the license lacks the function */
		fallback: Snippet;
	}

	let { href, feature, fallback }: Props = $props();

	const item = $derived(leftoverItem(href)!);
	const role = roleName(page.data.session.role);
	let phase = $state<'loading' | 'ready' | 'failed' | 'refused'>('loading');
	let list = $state.raw<Leftover[]>([]);
	let removing = $state.raw<Leftover | null>(null);
	let busy = $state(false);
	// where the focus returns: the button that asked, or the banner when its row went
	let opener: HTMLElement | undefined;
	let banner = $state<HTMLElement>();
	const askable = $derived(mayAsk(page.data.features, role, item.ownLeftover));
	const action = (row: Leftover | null) => row?.action ?? m.leftover_delete();

	async function load() {
		try {
			list = await readLeftovers(item.leftover!, role);
			phase = 'ready';
		} catch (e) {
			if (ConnectError.from(e).code === Code.PermissionDenied) {
				phase = 'refused';
				return;
			}
			phase = 'failed';
			failToast(e);
		}
	}

	async function cancel() {
		removing = null;
		await tick();
		opener?.focus();
	}

	// an "mfa required" refusal opens the step-up dialog (#lib/api transport) and repeats the call
	async function remove() {
		const row = removing;
		removing = null;
		if (!row) return;
		busy = true;
		await removeLeftover(row, href);
		await load();
		busy = false;
		await tick();
		banner?.focus();
	}

	onMount(() => {
		if (askable) load();
	});
</script>

{#if !askable || phase === 'refused'}
	{@render fallback()}
{:else if phase === 'loading'}
	<Skeleton variant="text" lines={4} />
{:else}
	<div bind:this={banner} tabindex="-1">
		<Banner tone="info">{m.leftover_intro({ feature })}{list.some((row) => !row.remove) ? ` ${m.leftover_owner_only()}` : ''}</Banner>
	</div>
	{#if phase === 'failed'}
		<LoadFailed onretry={load} />
	{:else if list.length === 0}
		<EmptyState icon={item.icon} title={m.leftover_none()} />
	{:else}
		<Table>
			{#snippet header()}
				<th>{m.field_name()}</th>
				<th></th>
			{/snippet}
			{#each list as row, i (i)}
				<tr>
					<td>
						<CellLead icon={row.icon ?? item.icon}>
							{row.name}
							{#snippet sub()}{row.detail}{/snippet}
						</CellLead>
					</td>
					<td class="end">
						{#if row.remove}
							<Button
								size={40}
								scheme="w"
								variant="plain"
								iconLeft={row.actionIcon ?? 'trash'}
								aria-label="{action(row)}: {row.name}"
								disabled={busy || row.blocked}
								onclick={(e) => ((opener = e.currentTarget), (removing = row))}
							>
								{action(row)}
							</Button>
						{/if}
					</td>
				</tr>
			{/each}
		</Table>
	{/if}
{/if}

<Modal open={removing !== null} onclose={cancel} title="{action(removing)}: {removing?.name}">
	<p>{removing?.confirm}</p>
	<FrozenNote />
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={cancel}>{m.common_cancel()}</Button>
		<Button size={40} scheme="w" variant="solid" onclick={remove}>{action(removing)}</Button>
	{/snippet}
</Modal>

<style>
	.end {
		text-align: right;
	}
</style>
