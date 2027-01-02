<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import { sessions } from '#lib/api.js';
	import { Banner, Button } from '#lib/ui/index.js';
	import type { Session } from '#lib/gen/werbot/v1/session_pb.js';
	import { fmt } from '#lib/format.js';
	import { canControlSession, mayRun } from '#lib/sessions/access.js';
	import TerminateDrawer from '#lib/sessions/TerminateDrawer.svelte';
	import { failToast } from '#lib/errors.js';
	import PageBody from '#lib/shell/PageBody.svelte';
	import PageHeader from '#lib/shell/PageHeader.svelte';
	import StreamView from '#lib/terminal/StreamView.svelte';
	import { m } from '#lib/paraglide/messages.js';

	const id = $derived(page.params.id ?? '');
	let session = $state<Session>();
	let terminating = $state(false);

	const name = $derived(session?.resourceName);
	const control = $derived(!!session && mayRun(session) && canControlSession(page.data.session?.role, page.data.session?.user?.login, session.userLogin));

	const load = () => sessions.getSession({ id }).then((r) => (session = r.session), failToast);

	onMount(() => void load());
</script>

<PageHeader
	title={m.live_title({ resource: name || id })}
	breadcrumbs={[
		{ label: m.sessions_title(), href: '/activity/sessions' },
		{ label: name || id, href: `/activity/sessions/${id}` },
		{ label: m.sessions_watch() }
	]}
>
	{#snippet toolbar()}
		{#if control}
			<Button scheme="g" variant="plain" size={40} iconLeft="close" onclick={() => (terminating = true)}>{m.live_terminate()}</Button>
		{/if}
	{/snippet}
</PageHeader>
<TerminateDrawer id={terminating ? id : null} onclose={() => (terminating = false)} onterminated={load} />
<PageBody fill>
	{#if session?.gatewayAway}
		<Banner tone="warning">{m.sessions_gateway_away_hint({ time: fmt(session.endedAt) })}</Banner>
	{:else}
		{#key id}
			<StreamView path={`/api/sessions/${id}/live`} />
		{/key}
	{/if}
</PageBody>
