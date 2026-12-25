<script lang="ts">
	import { onMount } from 'svelte';
	import { anyIs, anyUnpack } from '@bufbuild/protobuf/wkt';
	import { Banner, Checkbox, type SelectOption } from '#lib/ui/index.js';
	import { teams } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import FieldRow from '#lib/FieldRow.svelte';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import FormField from '#lib/FormField.svelte';
	import { ConfigSchema } from '#lib/gen/werbot/connector/kubernetes/v1/kubernetes_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { caError, groupNames, impersonatedGroups, kubeConfigValue, serverError, slugError, systemGroups } from '../kube.js';
	import type { ConfigFormProps } from './index.js';
	import GroupMappings, { type KubeRow } from './KubeGroupMappings.svelte';
	import HelmInstall from './KubeHelmInstall.svelte';

	let { initial, gatewayId = '', onchange }: ConfigFormProps = $props();

	// svelte-ignore state_referenced_locally
	const current = initial?.config && anyIs(initial.config, ConfigSchema) ? anyUnpack(initial.config, ConfigSchema) : undefined;
	let mode = $state(current?.mode || 'in_cluster');
	let server = $state(current?.server ?? '');
	let caPem = $state(current?.caPem ?? '');
	let slug = $state(current?.slug ?? '');
	let allowSystemGroups = $state(current?.allowSystemGroups ?? false);
	let rows = $state<KubeRow[]>(current?.groupMap.map(({ teamId, groups }) => ({ teamId, text: groups.join('\n') })) ?? []);
	// an empty server field is not an error until it has been left
	let serverLeft = $state(false);
	let teamOptions = $state.raw<SelectOption[]>([]);

	const cloud = (value: string, name: string) => ({ value, label: m.resources_kube_mode_unavailable({ name }), disabled: true });
	const modes = [
		{ value: 'in_cluster', label: m.resources_kube_mode_in_cluster() },
		{ value: 'kubeconfig', label: m.resources_kube_mode_kubeconfig() },
		cloud('eks', 'EKS'),
		cloud('gke', 'GKE'),
		cloud('aks', 'AKS')
	];

	const groupMap = $derived(rows.map((r) => ({ teamId: r.teamId, groups: groupNames(r.text) })));
	const system = $derived(systemGroups(groupMap));
	const groups = $derived(impersonatedGroups(groupMap, allowSystemGroups));

	onMount(() => {
		teams.listTeams({}).then((r) => (teamOptions = r.teams.map((t) => ({ value: t.id, label: t.name }))), failToast);
	});

	$effect(() => {
		try {
			onchange(kubeConfigValue({ mode, server, caPem, slug, groupMap, allowSystemGroups }));
		} catch {
			onchange({});
		}
	});
</script>

<FieldRow even>
	<div>
		<FilledSelect label={m.resources_kube_mode()} options={modes} bind:value={mode} />
		<!-- beside the hint of the slug: the start state of the wizard has no room for a line of its own -->
		{#if mode === 'kubeconfig'}<p class="hint">{m.resources_kube_kubeconfig_later()}</p>{/if}
	</div>
	<FormField label={m.resources_site_slug()} bind:value={slug} maxlength={63} hint={m.resources_kube_slug_hint()} error={slugError(slug)} />
</FieldRow>
{#if mode === 'kubeconfig'}
	<FieldRow even>
		<FormField
			label={m.resources_kube_server()}
			bind:value={server}
			placeholder="https://k8s.example.com:6443"
			maxlength={2048}
			required
			hint={m.resources_kube_server_required()}
			onblur={() => (serverLeft = true)}
			error={serverLeft || server ? serverError(server) : ''}
		/>
		<div class="ca">
			<FormField label={m.resources_kube_ca_pem()} bind:value={caPem} multiline rows={1} spellcheck="false" placeholder="-----BEGIN CERTIFICATE-----" error={caError(caPem)} />
		</div>
	</FieldRow>
{/if}
<GroupMappings teamOptions={[{ value: '*', label: m.resources_kube_everyone() }, ...teamOptions]} bind:rows />
{#if system.length || allowSystemGroups}
	<Banner tone="alert">{m.resources_kube_system_warning()}</Banner>
	<Checkbox bind:checked={allowSystemGroups}>{m.resources_kube_allow_system()}</Checkbox>
{/if}
{#if mode === 'in_cluster' && gatewayId}
	<HelmInstall {gatewayId} {groups} />
{/if}

<style>
	.hint {
		margin: 0;
		padding: var(--miso-sp-04) var(--miso-sp-04) 0;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	/* one row as high as its neighbour, growing with a pasted certificate */
	.ca :global(textarea) {
		box-sizing: border-box;
		field-sizing: content;
		min-height: 60px;
		max-height: 140px;
	}
</style>
