<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { FilledField, Toggle } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/redis/v1/redis_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import DbTlsFields from './DbTlsFields.svelte';
	import { redisConfigValue, type ConfigFormProps } from './index.js';

	let { initial, onchange, onrare }: ConfigFormProps = $props();

	$effect(() => onrare(rare));

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let host = $state(current?.host ?? '');
	let port = $state(String(current?.port || 6379));
	let tlsMode = $state(current?.tlsMode || 'verify-full');
	let caPem = $state(current?.caPem ?? '');
	let username = $state(current?.username ?? '');
	let agentUsername = $state(current?.agentUsername ?? '');
	let recordValues = $state(current?.recordValues ?? true);

	$effect(() => {
		try {
			onchange(redisConfigValue({ host, port, tlsMode, caPem, username, agentUsername, recordValues }));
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
	<FormField label={m.resources_postgres_username()} bind:value={username} maxlength={256} hint={m.resources_redis_username_hint()} />
</FieldRow>

{#snippet rare()}
	<DbTlsFields bind:mode={tlsMode} bind:caPem>
		<FilledField label={m.resources_agent_username()} bind:value={agentUsername} maxlength={256} autocomplete="off" />
	</DbTlsFields>
	<Toggle bind:checked={recordValues}>{m.resources_redis_record_values()}</Toggle>
{/snippet}
