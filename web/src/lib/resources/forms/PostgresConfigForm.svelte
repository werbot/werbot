<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { FilledField, Toggle } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/postgres/v1/postgres_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import DbTlsFields from './DbTlsFields.svelte';
	import { postgresConfigValue, type ConfigFormProps } from './index.js';

	let { initial, onchange, onrare }: ConfigFormProps = $props();

	$effect(() => onrare(rare));

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let host = $state(current?.host ?? '');
	let port = $state(String(current?.port || 5432));
	let database = $state(current?.database ?? '');
	let allowedDatabases = $state(current?.allowedDatabases.join(', ') ?? '');
	let sslmode = $state(current?.sslmode || 'verify-full');
	let caPem = $state(current?.caPem ?? '');
	let recordParams = $state(current?.recordParams ?? true);
	let username = $state(current?.username ?? '');
	let secretTables = $state(current?.secretTables.join(', ') ?? '');
	let agentUsername = $state(current?.agentUsername ?? '');

	$effect(() => {
		try {
			onchange(postgresConfigValue({ host, port, database, allowedDatabases, sslmode, caPem, recordParams, username, secretTables, agentUsername }));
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
	<FilledField label={m.resources_postgres_username()} bind:value={username} maxlength={63} required />
	<FilledField label={m.resources_postgres_database()} bind:value={database} />
</FieldRow>
{#snippet rare()}
	<DbTlsFields bind:mode={sslmode} bind:caPem>
		<FormField label={m.resources_postgres_allowed_databases()} bind:value={allowedDatabases} placeholder="app, reports_*" />
	</DbTlsFields>
	<FieldRow even>
		<FormField label={m.resources_secret_tables()} bind:value={secretTables} placeholder="public.tokens, *.secrets" hint={m.resources_secret_tables_hint()} />
		<FilledField label={m.resources_agent_username()} bind:value={agentUsername} maxlength={63} autocomplete="off" />
	</FieldRow>
	<Toggle bind:checked={recordParams}>{m.resources_postgres_record_params()}</Toggle>
{/snippet}
