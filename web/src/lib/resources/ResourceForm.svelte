<script lang="ts" module>
	import type { Duration } from '@bufbuild/protobuf/wkt';
	import type { ConfigValue } from './forms/index.js';

	export type ResourceValues = ConfigValue & {
		name: string;
		type: string;
		/** set when created from a preset: `type` is then its base type */
		presetId?: string;
		gatewayId: string;
		labels: Record<string, string>;
		idleTimeout?: Duration;
		maxDuration?: Duration;
	};
</script>

<script lang="ts">
	import { onMount, type Snippet } from 'svelte';
	import { Code, ConnectError } from '@connectrpc/connect';
	import { create } from '@bufbuild/protobuf';
	import { DurationSchema } from '@bufbuild/protobuf/wkt';
	import { Button, FilledField } from '#lib/ui/index.js';
	import FilledSelect from '#lib/FilledSelect.svelte';
	import { gateways } from '#lib/api.js';
	import { isConsole } from '#lib/apps/console.js';
	import { failToast } from '#lib/errors.js';
	import type { Gateway } from '#lib/gen/werbot/v1/gateway_pb.js';
	import type { Resource, ResourceType } from '#lib/gen/werbot/v1/resource_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import FormField from '#lib/FormField.svelte';
	import FieldRow from '#lib/FieldRow.svelte';
	import { withoutGateway } from './forms/consoles.js';
	import { configFormFor } from './forms/index.js';
	import LabelsEditor from './LabelsEditor.svelte';
	import MoreSettings from './MoreSettings.svelte';
	import { typeLabel } from './icons.js';
	import { isBuiltinPreset, typeKey } from './presets.js';
	import { labelsFromRows, rowsFromLabels } from './labels.js';

	interface Props {
		types: ResourceType[];
		initial?: Resource;
		/** typeKey of the tile chosen in the wizard when creating */
		picked?: string;
		onsubmit: (v: ResourceValues) => void;
		/** create wizard: the form's id, for the Save in the footer of the window; the rare fields are folded */
		formId?: string;
		/** bound: Save can be pressed */
		ready?: boolean;
		/** the pool list failed to load (default: toast) */
		onpoolerror?: (e: unknown) => void;
	}

	let { types, initial, picked = initial?.type ?? '', onsubmit, formId, ready = $bindable(false), onpoolerror = failToast }: Props = $props();

	// svelte-ignore state_referenced_locally
	let name = $state(initial?.name ?? '');
	// svelte-ignore state_referenced_locally
	let rows = $state(rowsFromLabels(initial?.labels ?? {}));
	// svelte-ignore state_referenced_locally
	let gatewayId = $state(initial?.gatewayId ?? '');
	let pools = $state<Gateway[]>([]);
	let loaded = $state(false);
	let value = $state.raw<ConfigValue>({});
	// the rare fields of the config form, shown with the timeouts and labels
	let rare = $state.raw<Snippet>();
	// timeouts are edited in minutes; empty means the gateway default
	// svelte-ignore state_referenced_locally
	let idleMinutes = $state(minutes(initial?.idleTimeout));
	// svelte-ignore state_referenced_locally
	let maxMinutes = $state(minutes(initial?.maxDuration));

	let type = $derived(types.find((t) => typeKey(t) === picked));
	let valid = $derived(!!value.config || value.configJson !== undefined);
	let baseType = $derived(type?.baseType || type?.name || picked);
	let Form = $derived(configFormFor(baseType));
	// a cloud console has no gateway: no pool and no session limits
	let poolless = $derived(isConsole(baseType));

	$effect(() => {
		ready = valid && loaded;
	});

	// returns nothing: a form calls it from an effect, which would take a returned snippet for its teardown
	function setRare(fields: Snippet) {
		rare = fields;
	}

	onMount(async () => {
		try {
			({ gateways: pools } = await gateways.listGateways({}));
			if (!gatewayId) gatewayId = pools[0]?.id ?? '';
		} catch (e) {
			// members may lack the role: the server then picks the pool
			if (ConnectError.from(e).code !== Code.PermissionDenied) onpoolerror(e);
		}
		loaded = true;
	});

	function minutes(d?: Duration) {
		return d ? String(Number(d.seconds) / 60) : '';
	}

	const duration = (min: string) => (min ? create(DurationSchema, { seconds: BigInt(Math.round(Number(min) * 60)) }) : undefined);

	function submit(e: SubmitEvent) {
		e.preventDefault();
		if (!valid) return;
		const values: ResourceValues = {
			...value,
			name,
			type: baseType,
			// a built-in preset is named by config.preset
			presetId: type && !isBuiltinPreset(type) ? type.presetId : undefined,
			gatewayId,
			labels: labelsFromRows(rows),
			idleTimeout: duration(idleMinutes),
			maxDuration: duration(maxMinutes)
		};
		onsubmit(withoutGateway(baseType, values));
	}
</script>

<form id={formId} class:capped={!!initial} onsubmit={submit}>
	<!-- one row for both: the wizard step fits without scrolling. The row stays the same element when the pools arrive,
	     so the name being typed keeps its focus -->
	<div class={['name-row', !poolless && pools.length > 1 && 'name-row--pool']}>
		<FilledField label={m.resources_name()} bind:value={name} required maxlength={63} />
		{#if !poolless && pools.length > 1}
			<FilledSelect label={m.resources_gateway_label()} options={pools.map((p) => ({ value: p.id, label: p.name }))} bind:value={gatewayId} />
		{/if}
	</div>
	{#if initial}<FilledField label={m.resources_type()} value={typeLabel(initial.type)} disabled />{/if}
	{#if type}
		{#key picked}
			<Form {type} {types} {initial} {gatewayId} onchange={(v) => (value = v)} onrare={setRare} />
		{/key}
	{/if}
	{#if formId}
		<MoreSettings {valid}>{@render rest()}</MoreSettings>
	{:else}
		{@render rest()}
		<div class="wb-actions">
			<Button size={40} type="submit" variant="solid" disabled={!ready}>{m.resources_save()}</Button>
		</div>
	{/if}
</form>

{#snippet rest()}
	{@render rare?.()}
	{#if !poolless}
		<FieldRow even>
			<FormField label={m.resources_idle_timeout()} bind:value={idleMinutes} type="number" min={1} max={1440} hint={m.resources_timeout_hint()} />
			<FormField label={m.resources_max_duration()} bind:value={maxMinutes} type="number" min={1} max={10080} hint={m.resources_timeout_hint()} />
		</FieldRow>
	{/if}
	<LabelsEditor bind:rows />
{/snippet}

<style>
	form {
		display: flex;
		flex-direction: column;
		gap: var(--miso-sp-12);
	}

	.name-row {
		display: grid;
		grid-template-columns: minmax(0, 1fr);
		gap: var(--miso-sp-12);
		align-items: start;
	}

	@media (min-width: 601px) {
		.name-row--pool {
			grid-template-columns: repeat(2, minmax(0, 1fr));
		}
	}

	form.capped {
		max-width: 480px;
	}

	/* stays reachable while the page scrolls */
	.wb-actions {
		position: sticky;
		bottom: 0;
		padding: var(--miso-sp-12) 0 calc(var(--miso-sp-16) + var(--miso-sp-12));
		background: var(--miso-cont-top);
	}
</style>
