<script lang="ts">
	import { Banner, Button, Checkbox, InfoBlock, Modal } from '#lib/ui/index.js';
	import { classLabel } from '#lib/policies/classes.js';
	import type { PresetInfo } from '#lib/gen/werbot/connector/site/v1/site_pb.js';
	import { m } from '#lib/paraglide/messages.js';
	import { kindLabel } from '../credentialValue.js';
	import { approvalClasses } from '../presets.js';

	interface Props {
		/** config.preset */
		preset: string;
		info: PresetInfo;
		/** header SSO: the acknowledgement and the application's proxy allowlist */
		ack: boolean;
		allowlist: boolean;
	}

	let { preset, info, ack = $bindable(), allowlist = $bindable() }: Props = $props();

	let confirming = $state(false);

	// the wizard sets no credential: say what the Credentials tab will ask for
	const credential = $derived.by(() => {
		const headers = info.credentialHeaders.join(', ');
		if (info.headerCheck === 'secret') return m.resources_site_header_sso_secret_hint({ header: headers });
		if (info.credentialKind === 'none') return '';
		const kind = kindLabel(info.credentialKind);
		return m.resources_site_credential_hint({ kind: headers ? `${kind} (${headers})` : kind });
	});

	const notes = $derived(
		[
			info.paidEdition && m.presets_paid_edition({ edition: info.paidEdition }),
			info.minVersion && m.presets_min_version({ version: info.minVersion }),
			approvalClasses[preset] && m.resources_site_approval_note({ classes: approvalClasses[preset].map(classLabel).join(', ') }),
			credential
		].filter((note) => !!note)
	);

	// ticking the box asks first; unticking is free
	function onack(e: MouseEvent) {
		if (ack) ack = false;
		else {
			e.preventDefault();
			// a click on the label focuses nothing by itself: the confirmation gives the focus back to the box
			(e.currentTarget as HTMLElement).focus();
			confirming = true;
		}
	}

	function confirm() {
		ack = true;
		confirming = false;
	}
</script>

{#if notes.length}
	<InfoBlock>
		{#each notes as note (note)}<div>{note}</div>{/each}
	</InfoBlock>
{/if}
{#if info.ssoMode === 'header'}
	<Checkbox checked={ack} onclick={onack}>{m.resources_site_header_sso_ack()}</Checkbox>
	{#if info.headerCheck === 'allowlist'}
		<Checkbox bind:checked={allowlist}>{m.resources_site_header_sso_allowlist()}</Checkbox>
	{/if}
	<Modal bind:open={confirming} title={m.resources_site_header_sso_title()}>
		<Banner tone="warning">{m.resources_site_header_sso_warning()}</Banner>
		{#snippet footer()}
			<Button type="button" size={40} scheme="g" variant="plain" onclick={() => (confirming = false)}>{m.common_cancel()}</Button>
			<Button type="button" size={40} variant="solid" onclick={confirm}>{m.resources_site_header_sso_confirm()}</Button>
		{/snippet}
	</Modal>
{/if}
