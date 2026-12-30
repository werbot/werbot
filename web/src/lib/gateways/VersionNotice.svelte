<script lang="ts">
	import { InfoBlock } from '#lib/ui/index.js';
	import { m } from '#lib/paraglide/messages.js';
	import type { Outdated } from './versions.js';

	// the same two groups as the letter to the owners: refused now, refused by the next minor release
	let { list }: { list: Outdated[] } = $props();

	const refused = $derived(list.filter((o) => o.status === 'unsupported'));
	const working = $derived(list.filter((o) => o.status === 'deprecated'));
</script>

{#snippet group(items: Outdated[], text: string)}
	{#if items.length}
		<p>{text}</p>
		<ul>
			{#each items as o (o.id)}
				<li>{m.gateways_version_line({ host: o.host, pool: o.pool, version: o.version || m.gateways_version_unknown() })}</li>
			{/each}
		</ul>
	{/if}
{/snippet}

<InfoBlock tone={refused.length ? 'warning' : 'notice'} icon="exclam_triangle-line" title={m.gateways_version_title()}>
	{@render group(refused, m.gateways_version_refused_text())}
	{@render group(working, m.gateways_version_deprecated_text())}
	<p>{m.gateways_version_foot()}</p>
	<p><a href="https://docs.werbot.com/gateway/#versions" target="_blank" rel="noopener noreferrer">{m.gateways_version_docs()}</a></p>
</InfoBlock>

<style>
	p,
	ul {
		margin: 0 0 var(--miso-sp-08);
	}

	a {
		color: var(--miso-txt-link);
		text-decoration: underline;
	}

	ul {
		padding-left: var(--miso-sp-20);
	}
</style>
