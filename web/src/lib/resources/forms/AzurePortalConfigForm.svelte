<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import FormField from '#lib/FormField.svelte';
	import { ConfigSchema } from '#lib/gen/werbot/connector/azure_portal/v1/azure_portal_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import ConsoleSamlFields from './ConsoleSamlFields.svelte';
	import { AZURE_ACS, attributesText, azureEntityId, azurePortalConfigValue, isTenantId, nameIdFormats, parseAzureAttributes, spAfterTenantChange } from './consoles.js';
	import type { ConfigFormProps } from './index.js';

	let { initial, onchange, onrare }: ConfigFormProps = $props();

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let tenantId = $state(current?.tenantId ?? '');
	let spEntityId = $state(current?.spEntityId ?? '');
	let acsUrl = $state(current?.acsUrl ?? '');
	let nameIdFormat = $state(current?.nameIdFormat || nameIdFormats[0].value);
	let attributes = $state(attributesText(current?.attributes ?? {}));

	const tenant = $derived(tenantId.trim());

	function setTenant(next: string) {
		spEntityId = spAfterTenantChange(spEntityId, tenantId);
		tenantId = next;
	}

	$effect(() => {
		try {
			onchange(azurePortalConfigValue({ tenantId, spEntityId, acsUrl, nameIdFormat, attributes }));
		} catch {
			onchange({});
		}
	});
</script>

{#snippet tenantField()}
	<FormField label={m.resources_azure_portal_tenant_id()} bind:value={() => tenantId, setTenant} required maxlength={253} spellcheck="false" autocomplete="off" />
{/snippet}

<ConsoleSamlFields
	first={tenantField}
	selfId={initial?.id}
	{onrare}
	bind:spEntityId
	bind:acsUrl
	bind:nameIdFormat
	bind:attributes
	parse={parseAzureAttributes}
	stored={{ spEntityId: spEntityId.trim() || (isTenantId(tenant) ? azureEntityId(tenant) : ''), acsUrl: acsUrl.trim() || AZURE_ACS }}
	spHint={m.resources_azure_portal_sp_hint()}
	acsHint={m.resources_azure_portal_acs_hint()}
	spRequired={!!tenant && !isTenantId(tenant)}
	acsRequired={false}
/>
