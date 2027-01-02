<script lang="ts">
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { FilledField, Toggle } from '#lib/ui/index.js';
	import { ConfigSchema } from '#lib/gen/werbot/connector/ssh/v1/ssh_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import { sshConfigValue, type ConfigFormProps } from './index.js';

	let { initial, onchange, onrare }: ConfigFormProps = $props();

	$effect(() => onrare(rare));

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let host = $state(current?.host ?? '');
	let port = $state(String(current?.port ?? 22));
	let login = $state(current?.login ?? '');
	let portForwarding = $state(current?.portForwarding ?? false);
	let remoteForwarding = $state(current?.remoteForwarding ?? false);
	let hostCertRequired = $state(current?.hostCertRequired ?? false);
	let agentLogin = $state(current?.agentLogin ?? '');

	$effect(() => onchange(sshConfigValue({ host, port: Number(port) || 0, login, portForwarding, remoteForwarding, hostCertRequired, agentLogin })));
</script>

<FieldRow>
	<FilledField label={m.resources_ssh_host()} bind:value={host} required />
	<FilledField label={m.resources_ssh_port()} bind:value={port} type="number" min={1} max={65535} required />
</FieldRow>
<FieldRow even>
	<FilledField label={m.resources_ssh_login()} bind:value={login} required />
</FieldRow>

{#snippet rare()}
	<FieldRow even>
		<FilledField label={m.resources_ssh_agent_login()} bind:value={agentLogin} />
		<div class="toggles">
			<Toggle bind:checked={portForwarding}>{m.resources_ssh_port_forwarding()}</Toggle>
			<Toggle bind:checked={remoteForwarding}>{m.resources_ssh_remote_forwarding()}</Toggle>
			<Toggle bind:checked={hostCertRequired}>{m.resources_ssh_host_cert_required()}</Toggle>
		</div>
	</FieldRow>
{/snippet}

<style>
	/* centred against the agent login field next to it */
	.toggles {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
		align-self: center;
	}
</style>
