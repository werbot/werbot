<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { Banner, FilledField, Toggle } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/mysql/v1/mysql_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import { mysqlConfigValue, type ConfigFormProps } from './index.js';

	let { initial, onchange }: ConfigFormProps = $props();

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let host = $state(current?.host ?? '');
	let port = $state(String(current?.port || 3306));
	let database = $state(current?.database ?? '');
	let allowedDatabases = $state(current?.allowedDatabases.join(', ') ?? '');
	let tlsMode = $state(current?.tlsMode || 'verify-full');
	let caPem = $state(current?.caPem ?? '');
	let recordParams = $state(current?.recordParams ?? true);
	let username = $state(current?.username ?? '');
	let secretTables = $state(current?.secretTables.join(', ') ?? '');
	let agentUsername = $state(current?.agentUsername ?? '');

	const tlsOptions = [
		{ value: 'verify-full', label: m.resources_postgres_ssl_verify_full() },
		{ value: 'verify-ca', label: m.resources_postgres_ssl_verify_ca() },
		{ value: 'disable', label: m.resources_postgres_ssl_disable() }
	];

	$effect(() => {
		try {
			onchange(mysqlConfigValue({ host, port, database, allowedDatabases, tlsMode, caPem, recordParams, username, secretTables, agentUsername }));
		} catch {
			onchange({});
		}
	});
</script>

<FieldRow>
	<FilledField label={m.resources_ssh_host()} bind:value={host} required />
	<FilledField label={m.resources_ssh_port()} bind:value={port} type="number" min={1} max={65535} required />
</FieldRow>
<FieldRow even>
	<FilledField label={m.resources_postgres_username()} bind:value={username} maxlength={80} required />
	<FilledField label={m.resources_postgres_database()} bind:value={database} />
</FieldRow>
<FieldRow even>
	<FormField label={m.resources_postgres_allowed_databases()} bind:value={allowedDatabases} placeholder="app, reports_*" />
	<FilledSelect label={m.resources_postgres_sslmode()} options={tlsOptions} bind:value={tlsMode} />
</FieldRow>
{#if tlsMode === 'disable'}
	<Banner tone="warning">{m.resources_postgres_ssl_disable_warning()}</Banner>
{/if}
{#if tlsMode !== 'disable'}
	<FormField
		label={tlsMode === 'verify-ca' ? m.resources_postgres_ca_pem_required() : m.resources_postgres_ca_pem()}
		bind:value={caPem}
		required={tlsMode === 'verify-ca'}
		multiline
		rows={3}
		spellcheck="false"
		placeholder="-----BEGIN CERTIFICATE-----"
	/>
{/if}
<FieldRow even>
	<FormField label={m.resources_secret_tables()} bind:value={secretTables} placeholder="app.tokens, *.secrets" hint={m.resources_secret_tables_hint()} />
	<FilledField label={m.resources_agent_username()} bind:value={agentUsername} maxlength={80} autocomplete="off" />
</FieldRow>
<Toggle bind:checked={recordParams}>{m.resources_postgres_record_params()}</Toggle>
