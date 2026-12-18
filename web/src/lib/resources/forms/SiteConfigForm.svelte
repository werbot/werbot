<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { FilledField, Toggle } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/site/v1/site_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import { siteConfigValue, siteDefaults, type ConfigFormProps } from './index.js';

	let { initial, onchange }: ConfigFormProps = $props();

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let upstream = $state(current?.upstream ?? '');
	let caPem = $state(current?.caPem ?? '');
	let tlsSkipVerify = $state(current?.tlsSkipVerify ?? false);
	let slug = $state(current?.slug ?? '');
	let jwt = $state(current?.jwt ?? false);
	let jwtClaims = $state(current?.jwtClaims.join(', ') ?? '');
	let passAuthorization = $state(current?.passAuthorization ?? false);
	let logBodies = $state(current?.logBodies ?? false);
	let allowWebsocket = $state(current?.allowWebsocket ?? siteDefaults.allowWebsocket);

	$effect(() => {
		try {
			onchange(siteConfigValue({ upstream, caPem, tlsSkipVerify, slug, jwt, jwtClaims, passAuthorization, logBodies, allowWebsocket }));
		} catch {
			onchange({});
		}
	});
</script>

<FieldRow even>
	<FilledField label={m.resources_site_upstream()} bind:value={upstream} placeholder="https://grafana.example.com" maxlength={2048} required />
	<FormField label={m.resources_site_slug()} bind:value={slug} maxlength={63} hint={m.resources_site_slug_hint()} />
</FieldRow>
<FormField label={m.resources_site_ca_pem()} bind:value={caPem} multiline rows={3} spellcheck="false" placeholder="-----BEGIN CERTIFICATE-----" />
<div class="toggles">
	<Toggle bind:checked={tlsSkipVerify}>{m.resources_site_tls_skip_verify()}</Toggle>
	<Toggle bind:checked={allowWebsocket}>{m.resources_site_allow_websocket()}</Toggle>
	<Toggle bind:checked={passAuthorization}>{m.resources_site_pass_authorization()}</Toggle>
	<Toggle bind:checked={logBodies}>{m.resources_site_log_bodies()}</Toggle>
	<Toggle bind:checked={jwt}>{m.resources_site_jwt()}</Toggle>
</div>
{#if jwt}
	<FormField
		label={m.resources_site_jwt_claims()}
		bind:value={jwtClaims}
		placeholder="email, groups"
		hint={m.resources_site_jwt_aud_hint({ id: initial?.id || '<id>' })}
	/>
{/if}
{#if initial}<p class="hint">{m.resources_site_connect_hint({ name: initial.name })}</p>{/if}

<style>
	.toggles {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
	}

	.hint {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}
</style>
