<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { FilledField } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/elasticsearch/v1/elasticsearch_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FormField from '#lib/FormField.svelte';
	import { elasticsearchConfigValue, type ConfigFormProps } from './index.js';

	let { initial, onchange, onrare }: ConfigFormProps = $props();

	$effect(() => onrare(rare));

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let url = $state(current?.url ?? '');
	let caPem = $state(current?.caPem ?? '');
	let secretTables = $state(current?.secretTables.join(', ') ?? '');
	let username = $state(current?.username ?? '');
	let agentUsername = $state(current?.agentUsername ?? '');

	$effect(() => {
		try {
			onchange(elasticsearchConfigValue({ url, caPem, secretTables, username, agentUsername }));
		} catch {
			onchange({});
		}
	});
</script>

<FilledField label={m.resources_elasticsearch_url()} bind:value={url} placeholder="https://es.internal:9200" required />
<FieldRow even>
	<FilledField label={m.resources_postgres_username()} bind:value={username} maxlength={256} />
</FieldRow>

{#snippet rare()}
	<FieldRow even>
		<FilledField label={m.resources_agent_username()} bind:value={agentUsername} maxlength={256} autocomplete="off" />
	</FieldRow>
	<FormField label={m.resources_postgres_ca_pem()} bind:value={caPem} multiline rows={3} spellcheck="false" placeholder="-----BEGIN CERTIFICATE-----" />
	<FormField label={m.resources_secret_tables()} bind:value={secretTables} placeholder="audit-*, users" hint={m.resources_elasticsearch_secret_tables_hint()} />
{/snippet}
