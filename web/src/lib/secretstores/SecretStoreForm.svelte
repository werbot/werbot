<script lang="ts">
	import { page } from '$app/state';
	import { Banner, Button, Checkbox, Segmented, type SelectOption } from '#lib/ui/index.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import type { SecretStore, SecretStoreKind } from '#lib/gen/werbot/v1/secret_store_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import KindFields from './KindFields.svelte';
	import { authFields, kindFields, kindForm, methodsOf, offeredKinds, secretRequired, takesSecret, withKind, type StoreDraft } from './fields.js';

	interface Props {
		/** the form element id: the drawer footer submits it */
		id: string;
		draft: StoreDraft;
		/** the stored store being edited: its name is fixed */
		existing?: SecretStore;
		/** the organization's gateway pools */
		pools: SelectOption[];
		/** the store kinds of the server (ListSecretStoreKinds) */
		kinds: SecretStoreKind[];
		/** the store's kind is not offered (unlicensed, expired or gone): nothing can be changed */
		locked: boolean;
		onsubmit: () => void;
	}

	let { id, draft = $bindable(), existing, pools, kinds, locked, onsubmit }: Props = $props();

	const methodLabels: Record<string, () => string> = {
		jwt: m.secretstores_auth_jwt,
		kubernetes: m.secretstores_auth_kubernetes,
		approle: m.secretstores_auth_approle,
		token: m.secretstores_auth_token
	};
	const vault = $derived(draft.kind === 'vault');
	const form = $derived(kindForm(draft.kind));
	// unlicensed kinds are hidden; a stored store keeps showing its own kind and method
	const kindOptions = $derived(
		[...new Set([...offeredKinds(kinds, page.data.features), draft.kind])].map((k) => ({
			value: k,
			label: k === 'vault' ? m.secretstores_kind_vault() : (kindForm(k)?.label() ?? k)
		}))
	);
	const methods = $derived(
		[...new Set([...methodsOf(draft.kind, kinds), draft.method])].filter(Boolean).map((v) => ({
			value: v,
			label: (vault ? methodLabels[v] : form?.methodLabels?.[v])?.() ?? v
		}))
	);
	const versions = [
		{ value: '2', label: 'v2' },
		{ value: '1', label: 'v1' }
	];

	const fields = $derived(authFields(draft.method));
	const needSecret = $derived(secretRequired(draft, existing, kinds));
	const secretLabel = $derived(
		vault ? m.secretstores_secret() : (kindFields(draft.kind, draft.method).find((f) => f.secret)?.label() ?? m.secretstores_auth_secret())
	);

	const uid = $props.id();
	let poolsError = $state('');

	function togglePool(pool: string, on: boolean) {
		draft.poolIds = on ? [...draft.poolIds, pool] : draft.poolIds.filter((x) => x !== pool);
	}

	function submit(e: SubmitEvent) {
		e.preventDefault();
		poolsError = draft.poolIds.length ? '' : m.secretstores_pools_required();
		if (!poolsError) onsubmit();
	}
</script>

<form {id} onsubmit={submit}>
	{#if locked}<Banner tone="warning">{m.secretstores_kind_locked()}</Banner>{/if}
	<fieldset class="all" disabled={locked}>
		{#if !existing}
			<FormField label={m.secretstores_name()} hint={m.secretstores_name_hint()} bind:value={draft.name} required maxlength={63} pattern="[a-z0-9\-]+" />
		{/if}
		<!-- the drawer fits without scrolling (owner UI rule): short fields share rows -->
		<FieldRow even>
			<FilledSelect label={m.secretstores_kind()} options={kindOptions} disabled={!!existing && !locked} bind:value={() => draft.kind, (k) => (draft = withKind(draft, k, kinds))} />
			<FilledSelect label={m.secretstores_auth_method()} options={methods} bind:value={draft.method} />
		</FieldRow>
		<FormField
			label={m.secretstores_address()}
			bind:value={draft.address}
			type="url"
			required
			maxlength={2048}
			placeholder={vault ? 'https://vault.example.com:8200' : form?.address.placeholder}
		/>
		{#if draft.address.trim().toLowerCase().startsWith('http://')}
			<Banner tone="warning">{m.secretstores_http_warning()}</Banner>
		{/if}
		<FormField
			label={m.secretstores_ca_pem()}
			hint={m.secretstores_ca_pem_hint()}
			bind:value={draft.caPem}
			multiline
			rows={2}
			spellcheck="false"
			placeholder="-----BEGIN CERTIFICATE-----"
		/>

		{#if !vault}
			<KindFields bind:draft />
		{:else}
			<FieldRow even>
				<FormField label={m.secretstores_namespace()} bind:value={draft.namespace} maxlength={256} placeholder="team-a" spellcheck="false" />
				{#if fields.includes('role')}
					<FormField label={m.secretstores_role()} bind:value={draft.config.role} required maxlength={256} />
				{/if}
				{#if fields.includes('role_id')}
					<FormField label={m.secretstores_role_id()} bind:value={draft.config.role_id} required maxlength={256} autocomplete="off" />
				{/if}
				{#if fields.includes('mount')}
					<!-- the auth mount defaults to the method name on the server -->
					<FormField label={m.secretstores_mount()} bind:value={draft.config.mount} maxlength={128} placeholder={draft.method} />
				{/if}
				{#if fields.includes('audience')}
					<FormField label={m.secretstores_audience()} bind:value={draft.config.audience} maxlength={256} placeholder="vault" />
				{/if}
			</FieldRow>
			{#if draft.method === 'jwt'}
				<!-- a hint line, not a block: the drawer fits without scrolling -->
				<p class="hint">{m.secretstores_jwt_hint({ jwks: `${location.origin}/oauth/keys` })}</p>
			{:else if draft.method === 'token'}
				<Banner tone="warning">{m.secretstores_token_warning()}</Banner>
			{/if}
		{/if}
		{#if takesSecret(draft, kinds)}
			<!-- write only: the stored secret is never shown -->
			<FormField
				label={secretLabel}
				hint={needSecret ? undefined : m.secretstores_secret_keep()}
				bind:value={draft.secret}
				type="password"
				required={needSecret}
				maxlength={4096}
				autocomplete="new-password"
				spellcheck="false"
			/>
		{/if}

		{#if vault}
			<fieldset>
				<legend class="head">
					{m.secretstores_kv_mounts()}
					<Button type="button" variant="plain" size={28} onclick={() => draft.kvMounts.push({ mount: '', version: '2' })}>{m.secretstores_kv_add()}</Button>
				</legend>
				<p class="hint">{m.secretstores_kv_mounts_hint()}</p>
				{#each draft.kvMounts as row, i (i)}
					<div class="mount">
						<FormField label={m.secretstores_kv_mount()} bind:value={row.mount} required maxlength={128} placeholder="secret" spellcheck="false" />
						<div class="version" role="group" aria-labelledby="{uid}-v{i}">
							<span id="{uid}-v{i}" class="caption">{m.secretstores_kv_version()}</span>
							<Segmented size={32} options={versions} bind:value={row.version} />
						</div>
						<Button type="button" scheme="w" variant="plain" size={28} iconLeft="trash" onclick={() => draft.kvMounts.splice(i, 1)}>{m.secretstores_kv_remove()}</Button>
					</div>
				{/each}
			</fieldset>
		{/if}

		<fieldset>
			<legend>{m.secretstores_pools()}</legend>
			<div class="checks">
				{#each pools as p (p.value)}
					<Checkbox checked={draft.poolIds.includes(p.value)} onchange={(e) => togglePool(p.value, e.currentTarget.checked)}>{p.label}</Checkbox>
				{/each}
			</div>
			{#if poolsError}<p class="error">{poolsError}</p>{/if}
		</fieldset>
	</fieldset>
</form>

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	fieldset {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-08);
		margin: 0;
		padding: 0;
		border: 0;
	}

	.all {
		gap: var(--miso-sp-12);
	}

	/* the controls' own disabled look, once for the whole form (the kind select is not dimmed twice) */
	.all:disabled {
		opacity: 0.6;
	}

	legend {
		padding: 0;
		margin-bottom: var(--miso-sp-08);
		font: var(--miso-font-ui-13-semi);
	}

	.head {
		display: flex;
		align-items: center;
		justify-content: space-between;
		width: 100%;
	}

	.mount {
		display: grid;
		grid-template-columns: minmax(0, 1fr) auto auto;
		gap: var(--miso-sp-12);
		align-items: center;
	}

	.version {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-04);
	}

	.caption {
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.checks {
		display: flex;
		flex-wrap: wrap;
		gap: var(--miso-sp-08) var(--miso-sp-24);
	}

	.hint,
	.error {
		margin: 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	.error {
		color: var(--miso-txt-alert-major);
	}
</style>
