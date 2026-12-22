<script lang="ts">
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import type { StorageDraft, StorageField } from '#lib/orgdata/storage.js';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		id: string;
		draft: StorageDraft;
		/** false: an empty secret keeps the saved one */
		secretRequired: boolean;
		/** a request runs: what is typed now would be sent half or lost to the reload */
		busy: boolean;
		errors: Partial<Record<StorageField, string>>;
		onsubmit: (e: SubmitEvent) => void;
		oninput: () => void;
	}

	let { id, draft = $bindable(), secretRequired, busy, errors, onsubmit, oninput }: Props = $props();
</script>

<form {id} {onsubmit} {oninput}>
	<fieldset class="miso-dim-fieldset" disabled={busy}>
		<FormField label={m.orgdata_endpoint()} hint={m.orgdata_endpoint_hint()} error={errors.endpoint} maxlength={255} inputmode="url" bind:value={draft.endpoint} required />
		<FieldRow even>
			<FormField label={m.orgdata_bucket()} error={errors.bucket} maxlength={63} bind:value={draft.bucket} required />
			<FormField label={m.orgdata_prefix()} hint={m.orgdata_prefix_hint()} error={errors.prefix} maxlength={256} bind:value={draft.prefix} />
		</FieldRow>
		<FormField label={m.orgdata_region()} hint={m.orgdata_region_hint()} error={errors.region} maxlength={64} bind:value={draft.region} />
		<FormField label={m.orgdata_access_key()} error={errors.accessKey} maxlength={128} autocomplete="off" bind:value={draft.accessKey} required />
		<FormField
			type="password"
			label={m.orgdata_secret()}
			hint={secretRequired ? m.orgdata_secret_hint() : m.orgdata_secret_keep_hint()}
			error={errors.secretAccessKey}
			maxlength={1024}
			autocomplete="new-password"
			bind:value={draft.secretAccessKey}
			required={secretRequired}
		/>
	</fieldset>
</form>

<style>
	fieldset {
		display: flex;
		min-width: 0;
		flex-direction: column;
		gap: var(--miso-sp-12);
		margin: 0;
		padding: 0;
		border: 0;
	}
</style>
