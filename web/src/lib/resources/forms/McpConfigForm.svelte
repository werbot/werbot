<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { FilledField, Toggle } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/mcp/v1/mcp_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import { mcpAuthModes, mcpConfigValue, parseToolClasses, toolClassesText, type ConfigFormProps } from './index.js';

	let { initial, onchange, onrare }: ConfigFormProps = $props();

	$effect(() => onrare(rare));

	const modeLabels: Record<string, () => string> = {
		none: m.resources_mcp_auth_none,
		headers: m.resources_mcp_auth_headers,
		oauth: m.resources_mcp_auth_oauth,
		assertion: m.resources_mcp_auth_assertion
	};
	const modes = mcpAuthModes.map((value) => ({ value, label: modeLabels[value]() }));

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let url = $state(current?.url ?? '');
	let authMode = $state(current?.authMode || 'none');
	let oauthClientId = $state(current?.oauthClientId ?? '');
	let oauthScopes = $state(current?.oauthScopes.join(', ') ?? '');
	let toolClasses = $state(toolClassesText(current?.toolClasses ?? []));
	let trustAnnotations = $state(current?.trustAnnotations ?? false);
	let assertionAudience = $state(current?.assertionAudience ?? '');
	let caPem = $state(current?.caPem ?? '');

	const classesError = $derived.by(() => {
		try {
			parseToolClasses(toolClasses);
			return '';
		} catch {
			return m.resources_mcp_tool_classes_invalid();
		}
	});

	$effect(() => {
		try {
			onchange(mcpConfigValue({ url, authMode, oauthClientId, oauthScopes, toolClasses, trustAnnotations, assertionAudience, caPem }));
		} catch {
			onchange({});
		}
	});
</script>

<FieldRow>
	<FilledField label={m.resources_mcp_url()} bind:value={url} placeholder="https://mcp.example.com/mcp" maxlength={2048} required />
	<FilledSelect label={m.resources_mcp_auth_mode()} options={modes} bind:value={authMode} />
</FieldRow>
{#if authMode === 'oauth'}
	<FieldRow even>
		<FormField label={m.resources_mcp_oauth_client_id()} bind:value={oauthClientId} maxlength={255} autocomplete="off" hint={m.resources_mcp_oauth_client_id_hint()} />
		<FormField label={m.resources_mcp_oauth_scopes()} bind:value={oauthScopes} placeholder="read, write" />
	</FieldRow>
{:else if authMode === 'assertion'}
	<FormField label={m.resources_mcp_assertion_audience()} bind:value={assertionAudience} maxlength={2048} hint={m.resources_mcp_assertion_audience_hint()} />
{/if}
{#snippet rare()}
	<FormField
		label={m.resources_mcp_tool_classes()}
		bind:value={toolClasses}
		multiline
		rows={3}
		spellcheck="false"
		placeholder="delete_*: destructive"
		hint={m.resources_mcp_tool_classes_hint()}
		error={classesError}
	/>
	<FormField label={m.resources_postgres_ca_pem()} bind:value={caPem} multiline rows={3} spellcheck="false" placeholder="-----BEGIN CERTIFICATE-----" />
	<Toggle bind:checked={trustAnnotations}>{m.resources_mcp_trust_annotations()}</Toggle>
{/snippet}
