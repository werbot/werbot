<script lang="ts">
	import { Badge, Button, SettingsCard } from '#lib/ui/index.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import { settings } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import type { OrgSettings } from '#lib/gen/werbot/v1/settings_pb.js';
	import { m } from '#lib/paraglide/messages.js';

	interface Props {
		baseUrl: string;
		model: string;
		/** write-only: empty keeps the stored key; the server never sends it back */
		apiKey: string;
		/** base URL, model and a key are stored */
		configured: boolean;
		/** the page's validation of the key field */
		keyError: string;
		/** the key was removed: the page takes the new settings */
		oncleared: (s: OrgSettings | undefined) => void;
	}

	let { baseUrl = $bindable(), model = $bindable(), apiKey = $bindable(), configured, keyError, oncleared }: Props = $props();

	let busy = $state(false);

	// removes only the key; the page's unsaved edits stay
	async function clearKey() {
		busy = true;
		try {
			const res = await settings.updateSettings({ settings: { llmApiKey: '' }, updateMask: { paths: ['llm_api_key'] } });
			oncleared(res.settings);
		} catch (e) {
			failToast(e);
		}
		busy = false;
	}
</script>

<SettingsCard icon="sparkle" title={m.settings_llm_title()}>
	{#snippet actions()}
		{#if configured}<Badge tone="accent">{m.settings_llm_api_key_set()}</Badge>{/if}
	{/snippet}
	<div class="stack">
		<FormField label={m.settings_llm_base_url()} bind:value={baseUrl} type="url" maxlength={2048} placeholder="https://api.example.com/v1" />
		<FieldRow even>
			<FormField label={m.settings_llm_model()} bind:value={model} maxlength={128} />
			<FormField
				label={m.settings_llm_api_key()}
				error={keyError}
				bind:value={apiKey}
				type="password"
				autocomplete="new-password"
				spellcheck="false"
				maxlength={4096}
			/>
		</FieldRow>
		<p class="hint">{m.settings_llm_hint()}</p>
		{#if configured}
			<div><Button type="button" size={40} scheme="g" variant="plain" disabled={busy} onclick={clearKey}>{m.settings_llm_clear_key()}</Button></div>
		{/if}
	</div>
</SettingsCard>

<style>
	.stack {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
