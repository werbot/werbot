<script lang="ts">
	import { onMount, type Snippet } from 'svelte';
	import { Segmented } from '#lib/ui/index.js';
	import FormField from '#lib/FormField.svelte';
	import { secretStores } from '#lib/api.js';
	import { refSchemes } from '#lib/secretstores/fields.js';
	import { m } from '#lib/paraglide/messages.js';
	import { refPattern } from './credentialRef.js';

	interface Props {
		/** "value" (the value fields) or "ref" (a <scheme>:// reference) */
		mode: string;
		ref: string;
		/** the kind may be a reference; otherwise only the value fields show */
		allowed: boolean;
		/** the stored reference, "" for a value or none */
		current: string;
		/** the value fields */
		children: Snippet;
	}

	let { mode = $bindable(), ref = $bindable(), allowed, current, children }: Props = $props();

	const modes = [
		{ value: 'value', label: m.resources_credential_mode_value() },
		{ value: 'ref', label: m.resources_credential_mode_ref() }
	];

	// the reference prefixes of the server's store kinds; vault:// until they load or when they cannot
	let schemes = $state(['vault://']);
	onMount(() => {
		secretStores.listSecretStoreKinds({}).then((r) => (schemes = refSchemes(r.kinds)), () => {});
	});
</script>

{#if current}<p class="current">{m.resources_credential_ref_current({ ref: current })}</p>{/if}
{#if allowed}
	<Segmented size={32} options={modes} bind:value={mode} />
{/if}
{#if allowed && mode === 'ref'}
	<FormField
		label={m.resources_credential_ref()}
		bind:value={ref}
		hint={m.secretstores_ref_schemes({ schemes: schemes.join(', ') })}
		required
		maxlength={1024}
		pattern={refPattern(schemes)}
		placeholder="vault://store/mount/path#key"
		autocomplete="off"
		spellcheck="false"
	/>
{:else}
	{@render children()}
{/if}

<style>
	.current {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		font-family: var(--miso-font-mono);
		color: var(--miso-txt-secondary);
		overflow-wrap: anywhere;
	}
</style>
