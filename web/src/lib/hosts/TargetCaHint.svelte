<script lang="ts">
	import { onMount } from 'svelte';
	import { InfoBlock } from '#lib/ui/index.js';
	import { cas } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { m } from '#lib/paraglide/messages.js';
	import CopyKey from './CopyKey.svelte';

	// the target CA key a target must trust for the ssh_ca credential
	let targetKey = $state('');

	onMount(async () => {
		try {
			targetKey = (await cas.listCAs({})).cas.find((c) => c.purpose === 'target')?.publicKey ?? '';
		} catch (e) {
			failToast(e);
		}
	});
</script>

<InfoBlock title={m.cred_kind_ssh_ca()}>
	<p>{m.resources_ssh_ca_hint()}</p>
	{#if targetKey}<CopyKey value={targetKey} />{/if}
	<a class="link" href="/settings/ca">{m.ca_title()}</a>
</InfoBlock>

<style>
	p {
		margin: 0 0 var(--miso-sp-08);
	}

	.link {
		font-weight: 600;
		color: var(--miso-txt-link);
		text-decoration: none;
	}
</style>
