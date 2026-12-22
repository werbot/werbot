<script lang="ts">
	import { onMount, type Snippet } from 'svelte';
	import { Banner } from '#lib/ui/index.js';
	import { resources } from '#lib/api.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import type { Resource } from '#lib/gen/werbot/v1/resource_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { nameIdFormats, parseAttributes, sameServiceProvider } from './consoles.js';

	// the SAML fields both console types have
	interface Props {
		/** the resource being edited, never its own duplicate */
		selfId?: string;
		spEntityId: string;
		acsUrl: string;
		nameIdFormat: string;
		attributes: string;
		/** throws the reason why the server would refuse the attributes */
		parse?: (attributes: string) => unknown;
		/** a field of one type only: it shares the first row with the NameID format, so the modal does not scroll */
		first?: Snippet;
		/** entity ID and ACS URL as the server will store them */
		stored: { spEntityId: string; acsUrl: string };
		spHint?: string;
		acsHint?: string;
		spRequired: boolean;
		acsRequired: boolean;
	}

	let {
		selfId,
		spEntityId = $bindable(),
		acsUrl = $bindable(),
		nameIdFormat = $bindable(),
		attributes = $bindable(),
		parse = parseAttributes,
		first,
		stored,
		spHint,
		acsHint,
		spRequired,
		acsRequired
	}: Props = $props();

	let list = $state.raw<Resource[]>([]);
	const twins = $derived(sameServiceProvider(list, selfId, stored.spEntityId, stored.acsUrl));
	const invalid = $derived.by(() => {
		try {
			parse(attributes);
			return '';
		} catch (e) {
			return (e as Error).message;
		}
	});

	const insecure = $derived(acsUrl.trim() && !acsUrl.trim().startsWith('https://') ? m.resources_console_acs_https() : '');

	// only the warning needs the list: without it the form works as before
	onMount(() => {
		resources.listResources({}).then(
			(r) => (list = r.resources),
			() => {}
		);
	});
</script>

{#snippet format()}
	<FilledSelect label={m.resources_console_name_id_format()} options={nameIdFormats.map((f) => ({ value: f.value, label: f.label() }))} bind:value={nameIdFormat} />
{/snippet}

{#if first}
	<FieldRow even>
		{@render first()}
		{@render format()}
	</FieldRow>
{/if}
<FormField label={m.resources_console_sp_entity_id()} bind:value={spEntityId} hint={spHint} required={spRequired} maxlength={1024} spellcheck="false" autocomplete="off" />
<FormField label={m.resources_console_acs_url()} bind:value={acsUrl} hint={acsHint} error={insecure} required={acsRequired} type="url" maxlength={2048} autocomplete="off" />
{#if twins.length}<Banner tone="warning">{m.resources_console_duplicate({ names: twins.join(', ') })}</Banner>{/if}
{#if !first}{@render format()}{/if}
<FormField
	label={m.resources_console_attributes()}
	hint={m.resources_console_attributes_hint()}
	error={invalid}
	bind:value={attributes}
	multiline
	rows={2}
	spellcheck="false"
	autocomplete="off"
/>
