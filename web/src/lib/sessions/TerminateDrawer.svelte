<script lang="ts">
	import { Button, Drawer, toast } from '#lib/ui/index.js';
	import FormField from '#lib/FormField.svelte';
	import { sessions } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { TerminateOutcome } from '#lib/gen/werbot/v1/session_pb.js';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		/** session to terminate; null closes the drawer */
		id: string | null;
		onclose: () => void;
		/** the server took the request: the session may have ended */
		onterminated: () => void;
	}

	let { id, onclose, onterminated }: Props = $props();

	let reason = $state('');
	// the answer waits some seconds for the gateway
	let busy = $state(false);

	async function terminate(e: SubmitEvent) {
		e.preventDefault();
		const asked = id;
		if (!asked) return;
		busy = true;
		try {
			const { outcome } = await sessions.terminateSession({ id: asked, reason });
			if (outcome === TerminateOutcome.ENDED) toast({ tone: 'success', text: m.live_terminated() });
			else toast({ tone: 'warning', text: m.live_terminate_pending() });
			onterminated();
			// closed while it waited, and maybe open again for another session
			if (id !== asked) return;
			reason = '';
			onclose();
		} catch (err) {
			failToast(err);
		} finally {
			busy = false;
		}
	}
</script>

<Drawer bind:open={() => !!id, (v) => !v && onclose()} width={480} title={m.live_terminate_title()}>
	<form id="terminate-session" onsubmit={terminate}>
		<FormField multiline label={m.live_terminate_reason()} bind:value={reason} required maxlength={256} />
	</form>
	{#snippet footer()}
		<Button size={40} scheme="g" variant="plain" onclick={onclose}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="terminate-session" scheme="w" variant="solid" disabled={busy || !reason.trim()}>{m.live_terminate_confirm()}</Button>
	{/snippet}
</Drawer>
