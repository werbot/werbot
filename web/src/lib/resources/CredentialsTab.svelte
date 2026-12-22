<script lang="ts">
	import { page } from '$app/state';
	import { Badge, Banner, Button, FilledField, toast } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import { resources } from '#lib/api.js';
	import { errorMessage, failToast } from '#lib/errors.js';
	import KeyFileDrop from '#lib/KeyFileDrop.svelte';
	import { readPrivateKeyFile } from '#lib/sshkey.js';
	import type { Resource, ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import AdminCredential from './AdminCredential.svelte';
	import AgentCredential from './AgentCredential.svelte';
	import CredentialRef from './CredentialRef.svelte';
	import { refAllowed, refError } from './credentialRef.js';
	import { credentialBytes, kindLabel } from './credentialValue.js';
	import { hasAgentSlot } from './agentCredential.js';
	import { headersPlaceholder, preferredKind } from './presets.js';
	import { adminShown } from './adminCredential.js';
	import TargetCaHint from '#lib/hosts/TargetCaHint.svelte';

	/** preset: the one the resource was made from, it suggests the kind and the header names */
	let { resource = $bindable(), type, preset }: { resource: Resource; type?: ResourceType; preset?: ResourceType } = $props();

	const setLabels: Record<string, () => string> = {
		password: m.cred_set_password,
		private_key: m.cred_set_private_key,
		client_cert: m.cred_set_client_cert,
		api_key: m.cred_set_api_key,
		headers: m.cred_set_headers,
		oauth_client_secret: m.cred_set_oauth_client_secret,
		ssh_ca: m.cred_set_ssh_ca,
		basic: m.cred_set_basic,
		cookie: m.cred_set_cookie,
		kubeconfig: m.cred_set_kubeconfig
	};
	let picked = $state('');
	const kind = $derived(picked || preferredKind(type?.credentialKinds ?? [], preset));
	let value = $state('');
	let username = $state('');
	let mode = $state('value');
	let ref = $state('');
	const byRef = $derived(refAllowed(kind) && mode === 'ref');
	let fileName = $state('');
	let fileValue = '';
	let fileError = $state('');

	// a credential change reloads the resource: its kinds and agent status;
	// fail maps the error for the toast (a ref save names the store problem)
	async function change(action: () => Promise<unknown>, fail: (e: unknown) => unknown = (e) => e): Promise<boolean> {
		try {
			await action();
			const res = await resources.getResource({ id: resource.id });
			if (res.resource) resource = res.resource;
			toast({ tone: 'success', text: m.common_saved() });
			return true;
		} catch (e) {
			failToast(fail(e));
			return false;
		}
	}

	async function run(action: () => Promise<unknown>, fail?: (e: unknown) => unknown) {
		if (await change(action, fail)) value = username = ref = fileName = fileValue = fileError = '';
	}

	async function readKeyFile(file: File) {
		fileError = '';
		try {
			const read = await readPrivateKeyFile(file);
			if ('error' in read) {
				fileError = m.cred_file_too_large();
				return;
			}
			value = fileValue = read.key;
			fileName = file.name;
		} catch (e) {
			fileError = errorMessage(e);
		}
	}

	// the chip removes only what the file filled in, never text the user edited
	function clearFile() {
		if (value === fileValue) value = '';
		fileName = fileValue = '';
	}

	const save = (e: SubmitEvent) => {
		e.preventDefault();
		if (byRef) return run(() => resources.setCredential({ resourceId: resource.id, kind, ref: ref.trim() }), refError);
		return run(() => resources.setCredential({ resourceId: resource.id, kind, value: credentialBytes(kind, value, username) }));
	};
</script>

<p>
	<Badge tone={resource.credentialKind ? 'accent' : 'ghost'}>
		{resource.credentialKind ? (setLabels[resource.credentialKind] ?? (() => resource.credentialKind))() : m.cred_not_set()}
	</Badge>
	{m.cred_write_only()}
</p>
<form onsubmit={save}>
	<FilledSelect
		label={m.cred_kind()}
		options={(type?.credentialKinds ?? []).map((k) => ({ value: k, label: kindLabel(k) }))}
		value={kind}
		onchange={(v) => ((picked = v), (fileError = ''))}
	/>
	<CredentialRef bind:mode bind:ref allowed={refAllowed(kind)} current={resource.credentialRef}>
		{#if kind === 'private_key' || kind === 'client_cert'}
			<KeyFileDrop hint={kind === 'client_cert' ? m.cred_client_cert_hint() : m.cred_drop_hint()} {fileName} error={fileError} onfile={readKeyFile} onclear={clearFile} />
			<FormField label={kindLabel(kind)} bind:value multiline rows={8} autocomplete="off" spellcheck="false" required />
		{:else if kind === 'ssh_ca'}
			<TargetCaHint />
		{:else if kind === 'headers'}
			<!-- a JSON object of header names and values; the server checks names and refuses reserved ones -->
			<FormField label={kindLabel(kind)} bind:value multiline rows={4} autocomplete="off" spellcheck="false" placeholder={headersPlaceholder(preset?.sitePreset?.credentialHeaders ?? [])} required />
		{:else if kind === 'basic'}
			<FilledField label={m.cred_username()} bind:value={username} autocomplete="off" maxlength={256} required />
			<FilledField type="password" label={m.cred_kind_password()} bind:value autocomplete="new-password" />
		{:else if kind === 'kubeconfig'}
			<Banner tone="warning">{m.cred_kubeconfig_warning()}</Banner>
			<FormField label={kindLabel(kind)} bind:value multiline rows={8} autocomplete="off" spellcheck="false" required />
		{:else if kind === 'cookie'}
			<!-- a Cookie header value; the server refuses reserved names -->
			<FormField label={kindLabel(kind)} bind:value multiline rows={3} autocomplete="off" spellcheck="false" placeholder={m.cred_cookie_hint()} required />
		{:else}
			<FilledField type="password" label={kindLabel(kind)} bind:value autocomplete="new-password" required />
		{/if}
	</CredentialRef>
	<div class="wb-actions">
		<Button size={40} type="submit" variant="solid">{m.cred_save()}</Button>
		<Button size={40}
			type="button"
			scheme="w"
			variant="plain"
			disabled={!resource.credentialKind}
			onclick={() => run(() => resources.clearCredential({ resourceId: resource.id }))}
		>
			{m.cred_clear()}
		</Button>
	</div>
</form>
{#if type && hasAgentSlot([type], type.name)}
	<AgentCredential {resource} {type} run={change} />
{/if}
{#if type && adminShown(page.data.features, type.credentialKinds)}
	<AdminCredential {resource} run={change} />
{/if}

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
		max-width: 480px;
	}
</style>
