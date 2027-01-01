<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { Banner, Avatar, Button, PropertyRow, Skeleton, Spinner } from '#lib/ui/index.js';
	import { sessions } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import LoadFailed from '#lib/LoadFailed.svelte';
	import type { Session } from '#lib/gen/werbot/v1/session_pb.js';
	import { bytes, fmt } from '#lib/format.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import ClassChips from '#lib/policies/ClassChips.svelte';
	import PathChips from '#lib/policies/PathChips.svelte';
	import CastPlayer from '#lib/player/CastPlayer.svelte';
	import QueryLogTable from '#lib/sessions/QueryLogTable.svelte';
	import { isMe } from '#lib/me.js';
	import { canControlSession, mayRun } from '#lib/sessions/access.js';
	import { roleName, visiblePanels } from '#lib/features.js';
	import { sessionPanels } from '#lib/ext/panels.js';
	import TerminateDrawer from '#lib/sessions/TerminateDrawer.svelte';
	import ChildSessions from '#lib/sessions/ChildSessions.svelte';
	import { hiddenText } from '#lib/support-access.js';
	import { m } from '#lib/paraglide/messages.js';

	// one session for the life of the component: the route keys it by the id
	let { id }: { id: string } = $props();

	let session = $state<Session>();
	let failed = $state(false);
	let verified = $state<boolean>();
	let playerFailed = $state(false);
	let terminating = $state<string | null>(null);
	// a load may end after its page was left: its error belongs to no other page
	let left = false;
	onDestroy(() => (left = true));

	const control = $derived(!!session && canControlSession(page.data.session?.role, page.data.session?.user?.login, session.userLogin));

	const panels = $derived(visiblePanels(sessionPanels, page.data.features, roleName(page.data.session.role)));
	const querylog = $derived(session?.recordFormat === 'querylog');
	const finished = $derived(!!session?.recording?.finished);
	// what may be missing and why; the reason decides, a session may also have lost all of it
	const gap = $derived.by(() => {
		if (!session?.recording?.endUnknown) return '';
		const unkept = session.endReason === 'recording_unavailable';
		if (session.recording.chunks) return unkept ? m.sessions_recording_unkept() : m.sessions_recording_end_unknown();
		return unkept ? m.sessions_recording_none_unkept() : m.sessions_recording_none_end_unknown();
	});

	async function load() {
		failed = false;
		try {
			({ session } = await sessions.getSession({ id }));
		} catch (e) {
			if (left) return;
			failed = true;
			failToast(e);
		}
	}

	onMount(load);
</script>

<PageHeader
	title={session ? session.resourceName || session.id : ''}
	breadcrumbs={[{ label: m.sessions_title(), href: '/activity/sessions' }, { label: session ? session.resourceName || session.id : '' }]}
>
	{#snippet toolbar()}
		{#if control && session?.live}
			<Button scheme="g" variant="plain" size={40} iconLeft="eye" onclick={() => goto(`/activity/sessions/${session!.id}/live`)}>{m.sessions_watch()}</Button>
		{/if}
		{#if control && session && mayRun(session)}
			<Button scheme="g" variant="plain" size={40} iconLeft="close" onclick={() => (terminating = session!.id)}>{m.live_terminate()}</Button>
		{/if}
	{/snippet}
</PageHeader>
<TerminateDrawer id={terminating} onclose={() => (terminating = null)} onterminated={load} />
<PageBody>
	{#if failed}
		<LoadFailed onretry={load} />
	{:else if !session}
		<Skeleton variant="rect" height={240} />
	{:else if session}
		<div class="detail">
			<div class="detail__main">
				{#if session.gatewayAway}<Banner tone="warning">{m.sessions_gateway_away_hint({ time: fmt(session.endedAt) })}</Banner>{/if}
				<!-- above the recording, which may be long. Only an http or stream session runs others inside it (exec and
				     attach of a cluster), and a child has none of its own -->
				{#if !session.parentId && (session.kind === 'http' || session.kind === 'stream')}
					<ChildSessions parent={session} />
				{/if}
				{#if !session.recording?.chunks && session.endedAt}
					{#if !gap}<Banner tone="info">{m.sessions_recording_none()}</Banner>{/if}
				{:else if session.recording?.incomplete}
					<Banner tone="alert">{m.sessions_recording_incomplete()}</Banner>
				{:else if !finished}
					<Banner tone="info">{m.sessions_recording_pending()}</Banner>
				{:else if querylog}
					<!-- the table shows its own integrity banner -->
				{:else if verified === true}
					<Banner tone="success">{m.sessions_recording_verified()}</Banner>
				{:else if verified === false}
					<Banner tone="alert">{m.sessions_recording_failed()}</Banner>
				{/if}
				{#if gap}<Banner tone="warning">{gap}</Banner>{/if}
				{#if session.recording?.chunks && finished && verified === undefined && !playerFailed && !querylog}<Spinner />{/if}
				{#if session.recording?.chunks && querylog}
					<QueryLogTable src={`/api/recordings/${session.id}.querylog`} />
				{:else if session.recording?.chunks}
					<CastPlayer src={`/api/recordings/${session.id}.cast`} noPty={session.kind === 'exec'} onverified={(v) => (verified = v)} onerror={() => (playerFailed = true)} onretry={() => (playerFailed = false)} />
				{/if}
				{#each panels as panel (panel)}
					<panel.component item={session} />
				{/each}
			</div>
			<aside class="detail__props">
				<PropertyRow label={m.sessions_col_user()}>
					{#if session.userLogin}<span class={['user', isMe(session.userLogin) && 'wb-me']}><Avatar name={session.userLogin} size={24} />{session.userLogin}</span>{:else}—{/if}
				</PropertyRow>
				<PropertyRow label={m.sessions_col_resource()}>{session.resourceName || '—'}</PropertyRow>
				{#if session.parentId}<PropertyRow label={m.sessions_parent()}><a class="parent" href={`/activity/sessions/${session.parentId}`}>{m.sessions_parent_open()}</a></PropertyRow>{/if}
				{#if session.kind}<PropertyRow label={m.sessions_kind()}>{session.kind}</PropertyRow>{/if}
				{#if session.target}<PropertyRow label={m.sessions_target()}>{session.target}</PropertyRow>{/if}
				{#if session.command || session.textHidden}<PropertyRow label={m.sessions_col_command()}><code>{hiddenText(session.command, session.textHidden)}</code></PropertyRow>{/if}
				{#if session.classes.length > 0}<PropertyRow label={m.sessions_classes()}><ClassChips classes={session.classes} /></PropertyRow>{/if}
				{#if session.paths.length > 0}<PropertyRow label={m.sessions_paths()}><PathChips paths={session.paths} /></PropertyRow>{/if}
				<PropertyRow label={m.sessions_client_ip()}>{session.clientIp || '—'}</PropertyRow>
				<PropertyRow label={m.sessions_col_started()}>{fmt(session.startedAt)}</PropertyRow>
				<PropertyRow label={m.sessions_col_ended()}>{session.endRequested ? m.sessions_end_requested() : session.gatewayAway ? m.sessions_end_unconfirmed() : fmt(session.endedAt)}</PropertyRow>
				<PropertyRow label={m.sessions_end_reason()}>{(!session.gatewayAway && session.endReason) || '—'}</PropertyRow>
				<PropertyRow label={m.sessions_bytes_up()}>{bytes(session.bytesUp)}</PropertyRow>
				<PropertyRow label={m.sessions_bytes_down()}>{bytes(session.bytesDown)}</PropertyRow>
				{#if querylog}<PropertyRow label={m.sessions_queries()}>{String(session.queries)}</PropertyRow>{/if}
				{#if session.kind === 'datagram'}
					<PropertyRow label={m.sessions_datagrams_up()}>{session.datagramsUp}</PropertyRow>
					<PropertyRow label={m.sessions_datagrams_down()}>{session.datagramsDown}</PropertyRow>
				{/if}
			</aside>
		</div>
	{/if}
</PageBody>

<style>
	.detail {
		display: grid;
		grid-template-columns: 1fr 320px;
		gap: var(--miso-sp-16);
		align-items: start;
	}

	@media (max-width: 1023px) {
		.detail {
			grid-template-columns: minmax(0, 1fr);
		}
	}

	code {
		font-family: var(--miso-font-mono);
		font-size: 12px;
		overflow-wrap: anywhere;
	}

	.parent {
		color: var(--miso-txt-link);
		font-weight: 600;
		text-decoration: none;
	}

	.user {
		display: inline-flex;
		align-items: center;
		gap: var(--miso-sp-08);
	}

	/* status banner, spinner and player stack with a gap */
	.detail__main {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		min-width: 0;
	}

	.detail__props {
		background: var(--miso-cont-top);
		box-shadow: var(--miso-shadow-cont-minor-outline);
		border-radius: var(--miso-radius-08);
		padding: var(--miso-sp-16);
	}
</style>
