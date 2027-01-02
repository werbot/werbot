<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { FilledField, Toggle } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/site/v1/site_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import { BUILTIN } from '../icons.js';
	import { anyRole, otherAddress, presetDefaults } from '../presets.js';
	import { siteConfigValue, siteDefaults, type ConfigFormProps } from './index.js';
	import RoleRules from './RoleRules.svelte';
	import SitePresetFields from './SitePresetFields.svelte';

	let { type, types, initial, onchange, onrare }: ConfigFormProps = $props();

	$effect(() => onrare(rare));

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	// svelte-ignore state_referenced_locally
	const start = current ?? presetDefaults(type);
	// fixed for the life of the form: a resource keeps its preset
	const preset = start.preset;
	const info = $derived(types.find((t) => t.presetId === BUILTIN + preset)?.sitePreset);

	let upstream = $state(start.upstream);
	let caPem = $state(current?.caPem ?? '');
	let tlsSkipVerify = $state(current?.tlsSkipVerify ?? false);
	let slug = $state(current?.slug ?? '');
	let jwt = $state(current?.jwt ?? false);
	let jwtClaims = $state(current?.jwtClaims.join(', ') ?? '');
	let passAuthorization = $state(current?.passAuthorization ?? false);
	let logBodies = $state(current?.logBodies ?? false);
	let allowWebsocket = $state(current?.allowWebsocket ?? siteDefaults.allowWebsocket);
	let headerSsoAck = $state(current?.headerSsoAck ?? false);
	let headerSsoAllowlist = $state(current?.headerSsoAllowlist ?? false);
	let roleRules = $state(current?.roleRules.map(({ teamId, role }) => ({ teamId, role })) ?? []);

	// a preset that signs users in with the assertion sends it whatever the switch says
	const jwtLocked = $derived(info?.ssoMode === 'jwt');
	const jwtOn = $derived(jwtLocked || jwt);
	const hasRoles = $derived(!!info?.roles.length || anyRole.includes(preset));
	const presetAddress = $derived(otherAddress(upstream, info?.upstream ?? ''));

	$effect(() => {
		try {
			onchange(
				siteConfigValue({
					upstream, caPem, tlsSkipVerify, slug, jwt: jwtOn, jwtClaims, passAuthorization, logBodies, allowWebsocket,
					preset, headerSso: info?.ssoMode === 'header', headerSsoAck, headerSsoAllowlist, roleRules
				})
			);
		} catch {
			onchange({});
		}
	});
</script>

<FieldRow even>
	<div class="upstream">
		<FilledField label={m.resources_site_upstream()} bind:value={upstream} placeholder="https://grafana.example.com" maxlength={2048} required />
		<!-- always in the document: a screen reader announces a change of text, not a new region -->
		<p class={['warning', presetAddress && 'warning--shown']} role="status">{presetAddress ? m.resources_site_other_address({ origin: presetAddress }) : ''}</p>
	</div>
	<FormField label={m.resources_site_slug()} bind:value={slug} maxlength={63} hint={m.resources_site_slug_hint()} />
</FieldRow>

{#if info}
	<SitePresetFields {preset} {info} bind:ack={headerSsoAck} bind:allowlist={headerSsoAllowlist} />
	{#if initial && hasRoles}<RoleRules roles={info.roles} bind:rules={roleRules} />{/if}
{/if}

<!-- the wizard of a preset asks for what it needs only: the rest would not fit a laptop screen -->
{#if preset && !initial}
	<p class="hint">{hasRoles ? m.resources_site_later_roles() : m.resources_site_later()}</p>
{/if}

{#snippet rare()}
	{#if !preset || initial}
		<FormField label={m.resources_site_ca_pem()} bind:value={caPem} multiline rows={3} spellcheck="false" placeholder="-----BEGIN CERTIFICATE-----" />
		<div class="toggles">
			<Toggle bind:checked={tlsSkipVerify}>{m.resources_site_tls_skip_verify()}</Toggle>
			<Toggle bind:checked={allowWebsocket}>{m.resources_site_allow_websocket()}</Toggle>
			<Toggle bind:checked={passAuthorization}>{m.resources_site_pass_authorization()}</Toggle>
			<Toggle bind:checked={logBodies}>{m.resources_site_log_bodies()}</Toggle>
			<Toggle bind:checked={() => jwtOn, (v) => (jwt = v)} disabled={jwtLocked}>{m.resources_site_jwt()}</Toggle>
		</div>
		{#if jwtOn}
			<FormField
				label={m.resources_site_jwt_claims()}
				bind:value={jwtClaims}
				placeholder="email, groups"
				hint={m.resources_site_jwt_aud_hint({ id: initial?.id || '<id>' })}
			/>
		{/if}
	{/if}
	{#if initial}<p class="hint">{m.resources_site_connect_hint({ name: initial.name })}</p>{/if}
{/snippet}

<style>
	.upstream {
		min-width: 0;
	}

	/* two columns where they fit, so that the form fits a laptop screen */
	.toggles {
		display: grid;
		grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
		gap: var(--miso-sp-08) var(--miso-sp-16);
	}

	.warning,
	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
	}

	.warning {
		color: var(--miso-txt-notice-major);
	}

	.warning--shown {
		padding: var(--miso-sp-04) var(--miso-sp-04) 0;
	}

	.hint {
		color: var(--miso-txt-tertiary);
	}
</style>
