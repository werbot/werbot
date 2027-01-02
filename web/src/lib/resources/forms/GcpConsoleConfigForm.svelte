<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { ConfigSchema } from '#lib/gen/werbot/connector/gcp_console/v1/gcp_console_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import ConsoleSamlFields from './ConsoleSamlFields.svelte';
	import { attributesText, gcpConsoleConfigValue, nameIdFormats } from './consoles.js';
	import type { ConfigFormProps } from './index.js';

	let { initial, onchange, onrare }: ConfigFormProps = $props();

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let spEntityId = $state(current?.spEntityId ?? '');
	let acsUrl = $state(current?.acsUrl ?? '');
	let nameIdFormat = $state(current?.nameIdFormat || nameIdFormats[0].value);
	let attributes = $state(attributesText(current?.attributes ?? {}));

	$effect(() => {
		try {
			onchange(gcpConsoleConfigValue({ spEntityId, acsUrl, nameIdFormat, attributes }));
		} catch {
			onchange({});
		}
	});
</script>

<ConsoleSamlFields
	selfId={initial?.id}
	{onrare}
	bind:spEntityId
	bind:acsUrl
	bind:nameIdFormat
	bind:attributes
	stored={{ spEntityId: spEntityId.trim(), acsUrl: acsUrl.trim() }}
	spHint={m.resources_gcp_console_hint()}
	spRequired
	acsRequired
/>
