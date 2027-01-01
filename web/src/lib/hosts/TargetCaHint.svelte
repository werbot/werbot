<script lang="ts">
	import { onMount } from 'svelte';
	import { InfoBlock } from '#lib/ui/index.js';
	import { cas } from '#lib/api.js';
	import { failToast } from '#lib/errors.js';
	import { m } from '#lib/paraglide/messages.js';
	import CopyKey from './CopyKey.svelte';
	import { targetCaKeys } from './hosts.js';

	// the target CA keys a target must trust for the ssh_ca credential; next only during a rotation
	let keys = $state({ current: '', next: '' });

	onMount(async () => {
		try {
			keys = targetCaKeys((await cas.listCAs({})).cas);
		} catch (e) {
			failToast(e);
		}
	});
</script>

<InfoBlock title={m.cred_kind_ssh_ca()}>
	<p>{m.resources_ssh_ca_hint()}</p>
	{#if keys.current}<CopyKey value={keys.current} />{/if}
	{#if keys.next}
		<p class="next">{m.resources_ssh_ca_next_hint()}</p>
		<CopyKey value={keys.next} />
	{/if}
	<a class="link" href="/resources/ca">{m.ca_title()}</a>
</InfoBlock>

<style>
	p {
		margin: 0 0 var(--miso-sp-08);
	}

	.next {
		margin: var(--miso-sp-08) 0;
	}

	.link {
		display: inline-block;
		margin-top: var(--miso-sp-08);
		font-weight: 600;
		color: var(--miso-txt-link);
		text-decoration: none;
	}
</style>
