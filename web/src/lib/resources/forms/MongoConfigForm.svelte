<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { FilledField } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/mongodb/v1/mongodb_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import DbTlsFields from './DbTlsFields.svelte';
	import { mongoConfigValue, secretCollectionsValid, type ConfigFormProps } from './index.js';

	let { initial, onchange, onrare }: ConfigFormProps = $props();

	$effect(() => onrare(rare));

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let host = $state(current?.host ?? '');
	let port = $state(String(current?.port || 27017));
	let replicaSet = $state(current?.replicaSet ?? '');
	let tlsMode = $state(current?.tlsMode || 'verify-full');
	let caPem = $state(current?.caPem ?? '');
	let authDb = $state(current?.authDb ?? '');
	let allowedDatabases = $state(current?.allowedDatabases.join(', ') ?? '');
	let secretTables = $state(current?.secretTables.join(', ') ?? '');
	let username = $state(current?.username ?? '');
	let agentUsername = $state(current?.agentUsername ?? '');

	$effect(() => {
		try {
			onchange(mongoConfigValue({ host, port, replicaSet, tlsMode, caPem, authDb, allowedDatabases, secretTables, username, agentUsername }));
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
	<FilledField label={m.resources_postgres_username()} bind:value={username} maxlength={256} />
	<FilledField label={m.resources_mongodb_auth_db()} bind:value={authDb} placeholder="admin" maxlength={256} />
</FieldRow>
{#snippet rare()}
	<FieldRow even>
		<FilledField label={m.resources_mongodb_replica_set()} bind:value={replicaSet} maxlength={256} />
		<FormField label={m.resources_postgres_allowed_databases()} bind:value={allowedDatabases} placeholder="app, reports_*" />
	</FieldRow>
	<DbTlsFields bind:mode={tlsMode} bind:caPem />
	<FieldRow even>
		<FormField label={m.resources_secret_tables()} bind:value={secretTables} placeholder="app.tokens, *.secrets" hint={m.resources_mongodb_secret_tables_hint()} error={secretCollectionsValid(secretTables) ? '' : m.resources_mongodb_secret_tables_invalid()} />
		<FilledField label={m.resources_agent_username()} bind:value={agentUsername} maxlength={256} autocomplete="off" />
	</FieldRow>
{/snippet}
