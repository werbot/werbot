<script lang="ts">
	import { page } from '$app/state';
	import { Badge, Button, Drawer, PropertyRow, Skeleton, toast } from '#lib/ui/index.js';
	import FormField from '#lib/FormField.svelte';
	import { accessRequests } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { canExplain, roleName, visiblePanels } from '#lib/features.js';
	import { requestPanels } from '#lib/ext/panels.js';
	import { formatDuration } from '#lib/duration.js';
	import { fmt } from '#lib/format.js';
	import type { AccessRequest } from '#lib/gen/werbot/v1/access_request_pb.js';
	import { keepLast } from '#lib/keepLast.svelte.js';
	import LabelChips from '#lib/resources/LabelChips.svelte';
	import { m } from '#lib/paraglide/messages.js';
	import { hiddenText } from '#lib/support-access.js';
	import ClassChips from '#lib/policies/ClassChips.svelte';
	import PlanSteps from './PlanSteps.svelte';
	import StatusBadge from './StatusBadge.svelte';
	import VotesTable from './VotesTable.svelte';

	interface Props {
		/** the request to show (the page's ?id=); empty closes the drawer */
		id: string;
		/** the signed-in user's id: their own pending access request can be canceled */
		me: string;
		onclose: () => void;
		/** a decision or cancel changed the request: the page reloads its lists */
		onchanged: () => void;
	}

	let { id, me, onclose, onchanged }: Props = $props();

	let request = $state<AccessRequest | null>(null);
	let comment = $state('');
	let busy = $state(false);
	// the answer of Explain in this drawer; the request's stored explanation shows without it
	let explained = $state<{ id: string; text: string; cached: boolean } | null>(null);
	// keep the last request on screen while the close animation plays
	const shown = keepLast(() => request);
	const view = $derived(id ? request : shown.value);
	const explanation = $derived(explained?.id === view?.id ? explained : view?.explanation ? { text: view.explanation, cached: true } : null);
	const panels = $derived(visiblePanels(requestPanels, page.data.features, roleName(page.data.session.role)));
	const own = $derived(view?.requesterUserId === me && view?.status === 'pending' && view?.kind === 'access');

	// Approve, Deny and Cancel answer without the joined names and can_decide: read the request again
	async function reload(want: string) {
		try {
			const res = await accessRequests.getRequest({ id: want });
			if (want === id) request = res.request ?? null;
		} catch (e) {
			failToast(e);
			if (want === id) onclose();
		}
	}

	// a new id: drop the old request and load the new one (a data fetch, not derivable state)
	$effect(() => {
		request = null;
		comment = '';
		if (id) reload(id);
	});

	async function act(call: () => Promise<unknown>, message: string) {
		const target = id;
		busy = true;
		try {
			await call();
			toast({ tone: 'success', text: message });
			comment = '';
		} catch (e) {
			failToast(e);
		}
		busy = false;
		onchanged();
		await reload(target);
	}

	async function explain(rid: string) {
		busy = true;
		try {
			const res = await accessRequests.explainCommand({ id: rid });
			explained = { id: rid, text: res.text, cached: res.cached };
		} catch (e) {
			failToast(e);
		}
		busy = false;
	}
</script>

<Drawer bind:open={() => !!id, (v) => !v && onclose()} resizable snapPoints={[480, 720]} width={480} title={view?.kind === 'plan' ? m.requests_kind_plan() : view?.resourceName || m.requests_title()}>
	{#if view}
		{@const r = view}
		<PropertyRow label={m.requests_status()}>
			<StatusBadge status={r.status} />
			{#if r.breakGlass}<Badge tone="alert">{m.requests_break_glass()}</Badge>{/if}
			<!-- the risk modules computed at creation; it never changes -->
			{#if r.risk !== undefined}<Badge tone={r.risk >= 70 ? 'alert' : 'base'}>{m.requests_risk({ risk: r.risk })}</Badge>{/if}
		</PropertyRow>
		<PropertyRow label={m.requests_requester()}>{r.requesterLogin}</PropertyRow>
		{#if r.kind !== 'plan'}
			<PropertyRow label={m.requests_resource()}>
				{#if r.resourceId}{r.resourceName}{:else}<LabelChips labels={r.labelSelector} />{/if}
			</PropertyRow>
		{/if}
		{#if r.kind === 'command'}
			<PropertyRow label={m.requests_command()}><code>{hiddenText(r.command, r.textHidden)}</code></PropertyRow>
			<PropertyRow label={m.policies_commands_classes()}><ClassChips classes={r.classes} /></PropertyRow>
		{:else}
			<PropertyRow label={r.kind === 'plan' ? m.requests_plan_ttl() : m.requests_duration()}>{formatDuration(r.duration) || m.requests_duration_default()}</PropertyRow>
			<PropertyRow label={m.requests_reason()}>{r.reason || '—'}</PropertyRow>
		{/if}
		{#if r.ticket}<PropertyRow label={m.requests_ticket_label()}>{r.ticket}</PropertyRow>{/if}
		<PropertyRow label={m.requests_created()}>{fmt(r.createdAt)}</PropertyRow>
		{#if r.status === 'pending'}
			<PropertyRow label={m.requests_expires()}>{fmt(r.expiresAt)}</PropertyRow>
		{:else if r.decidedAt}
			<PropertyRow label={m.requests_decided()}>{fmt(r.decidedAt)}</PropertyRow>
		{/if}
		{#if r.comment}<PropertyRow label={m.requests_comment()}>{r.comment}</PropertyRow>{/if}
		{#if r.rule}
			<PropertyRow label={m.requests_rule()}>
				<Badge tone="ghost">{r.rule}</Badge>
				{m.requests_step({ step: r.step + 1 })}
			</PropertyRow>
			{#if r.status === 'pending' && r.stepDeadline}
				<PropertyRow label={m.requests_step_deadline()}>{fmt(r.stepDeadline)}</PropertyRow>
			{/if}
		{/if}
		{#if r.kind === 'plan'}
			<div class="steps">
				<span class="steps__title">{m.requests_plan_title()}</span>
				<PlanSteps steps={r.steps} hidden={r.textHidden} />
			</div>
		{/if}
		{#if r.votes.length > 0}
			<div class="steps">
				<span class="steps__title">{m.requests_votes_title()}</span>
				<VotesTable votes={r.votes} />
			</div>
		{/if}
		{#if explanation}
			<!-- the LLM answer is untrusted text: it renders as text, never as markup -->
			<div class="explain">
				<span class="explain__title">{m.requests_explanation_title()}{#if explanation.cached}<Badge tone="ghost">{m.requests_explanation_cached()}</Badge>{/if}</span>
				<p class="explain__text">{explanation.text}</p>
			</div>
		{:else if canExplain(r, page.data.features)}
			<div class="explain">
				<div><Button size={40} scheme="g" variant="plain" iconLeft="sparkle" disabled={busy} onclick={() => explain(r.id)}>{m.requests_explain()}</Button></div>
			</div>
		{/if}
		{#each panels as panel (panel)}
			<panel.component item={r} />
		{/each}
		{#if r.canDecide}
			<div class="comment"><FormField multiline label={m.requests_comment()} bind:value={comment} maxlength={1024} /></div>
		{/if}
	{:else}
		<Skeleton variant="text" lines={6} />
	{/if}
	{#snippet footer()}
		{#if view?.canDecide}
			{@const rid = view.id}
			<Button size={40} scheme="w" variant="solid" disabled={busy} onclick={() => act(() => accessRequests.deny({ id: rid, comment }), m.requests_denied())}>
				{m.requests_deny()}
			</Button>
			<Button size={40} variant="solid" disabled={busy} onclick={() => act(() => accessRequests.approve({ id: rid, comment }), m.requests_approved())}>
				{m.requests_approve()}
			</Button>
		{/if}
		{#if own && view}
			{@const rid = view.id}
			<!-- cancels the request, not the drawer -->
			<Button data-acts size={40} scheme="g" variant="plain" disabled={busy} onclick={() => act(() => accessRequests.cancel({ id: rid }), m.requests_canceled())}>
				{m.common_cancel()}
			</Button>
		{/if}
	{/snippet}
</Drawer>

<style>
	.comment,
	.steps,
	.explain {
		margin-top: var(--miso-sp-16);
	}

	.steps,
	.explain {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.steps__title,
	.explain__title {
		font: var(--miso-font-ui-13-semi);
	}

	.explain__title {
		display: inline-flex;
		align-items: center;
		gap: var(--miso-sp-08);
	}

	code {
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}

	.explain__text {
		margin: 0;
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
</style>
