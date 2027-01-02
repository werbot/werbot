<script lang="ts">
	import { Label, Tooltip } from '#lib/ui/index.js';

	let { labels, max = 3 }: { labels: Record<string, string>; max?: number } = $props();

	const pairs = $derived(Object.entries(labels).map(([k, v]) => `${k}=${v}`));
</script>

<span class="chips">
	{#each pairs.slice(0, max) as pair (pair)}<Label variant="soft"><span class="pair" title={pair}>{pair}</span></Label>{/each}
	{#if pairs.length > max}<Tooltip text={pairs.slice(max).join(', ')}><Label variant="soft">+{pairs.length - max}</Label></Tooltip>{/if}
</span>

<style>
	.chips {
		display: inline-flex;
		flex-wrap: wrap;
		gap: var(--miso-sp-04);
	}

	/* keys and values have up to 63 characters each */
	.pair {
		max-width: 200px;
		overflow: hidden;
		text-overflow: ellipsis;
	}

	/* a table has other columns to fit: a long pill is cut sooner on a narrow desktop */
	@media (min-width: 1024px) {
		:global(.miso-table) .pair {
			max-width: clamp(120px, 14vw - 40px, 200px);
		}
	}
</style>
