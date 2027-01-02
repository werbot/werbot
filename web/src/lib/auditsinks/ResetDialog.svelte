<script lang="ts">
	import { timestampFromDate } from '@bufbuild/protobuf/wkt';
	import { Button, Modal, toast } from '#lib/ui/index.js';
	import FilledShell from '#lib/FilledShell.svelte';
	import { auditSinks } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { AuditSink } from '#lib/gen/werbot/v1/audit_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { localDateTime } from './sink.js';

	// sink set opens the dialog; from starts a day back, in the browser's time zone, at each opening
	let { sink, onclose, ondone }: { sink: AuditSink | null; onclose: () => void; ondone: () => void } = $props();

	// recomputed when sink changes (the dialog opens); the field overrides it until then
	let from = $derived(sink ? localDateTime(new Date(Date.now() - 86_400_000)) : '');

	async function reset(e: SubmitEvent) {
		e.preventDefault();
		if (!sink) return;
		try {
			await auditSinks.reset({ id: sink.id, from: timestampFromDate(new Date(from)) });
			toast({ tone: 'success', text: m.audit_export_reset_done() });
			onclose();
			ondone();
		} catch (err) {
			failToast(err);
		}
	}
</script>

<Modal open={sink !== null} {onclose} title={m.audit_export_reset()}>
	<form id="sink-reset" onsubmit={reset}>
		<p>{m.audit_export_reset_hint()}</p>
		<FilledShell label={m.audit_export_reset_from()}>
			{#snippet children(id)}<input {id} type="datetime-local" bind:value={from} required />{/snippet}
		</FilledShell>
	</form>
	{#snippet footer()}
		<!-- the date is filled in already: an Enter in it would rewind the export -->
		<Button data-focus-first size={40} scheme="g" variant="plain" onclick={onclose}>{m.common_cancel()}</Button>
		<Button size={40} type="submit" form="sink-reset" variant="solid">{m.audit_export_reset()}</Button>
	{/snippet}
</Modal>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	p {
		margin: 0;
	}
</style>
