<script lang="ts">
	import { Icon, type IconName } from '#lib/ui/index.js';

	export interface Tile {
		value: string;
		label: string;
		icon: IconName;
		/** a short second line: what tells two apart */
		hint?: string;
	}

	interface Props {
		tiles: Tile[];
		label: string;
		onpick: (value: string) => void;
	}

	let { tiles, label, onpick }: Props = $props();
</script>

<!-- a long list takes smaller tiles, so that it fits a laptop screen -->
<div class={['grid', tiles.length > 12 && 'grid--dense']} role="group" aria-label={label}>
	{#each tiles as tile (tile.value)}
		<button type="button" class="tile" onclick={() => onpick(tile.value)}>
			<Icon name={tile.icon} size={32} />
			<span>{tile.label}</span>
			{#if tile.hint}<span class="hint">{tile.hint}</span>{/if}
		</button>
	{/each}
</div>

<style>
	.grid {
		display: grid;
		grid-template-columns: repeat(auto-fill, minmax(140px, 1fr));
		gap: var(--miso-sp-12);
	}

	.grid--dense {
		grid-template-columns: repeat(auto-fill, minmax(120px, 1fr));
		gap: var(--miso-sp-08);
	}

	.grid--dense .tile {
		min-height: 72px;
		padding: var(--miso-sp-04) var(--miso-sp-08);
		gap: var(--miso-sp-04);
	}

	.grid--dense .tile :global(svg) {
		width: 24px;
		height: 24px;
	}

	.hint {
		font: var(--miso-font-ui-11-reg);
		color: var(--miso-txt-tertiary);
	}

	.tile {
		display: flex;
		flex-direction: column;
		align-items: center;
		justify-content: center;
		gap: var(--miso-sp-08);
		min-height: 104px;
		padding: var(--miso-sp-16);
		border: 1px solid var(--miso-line-secondary);
		border-radius: var(--miso-radius-08);
		background: var(--miso-cont-top);
		font: var(--miso-font-ui-13-med);
		color: var(--miso-txt-primary);
		cursor: pointer;
	}

	/* color, not fill: outline icons draw with currentColor */
	.tile :global(svg) {
		color: var(--miso-txt-secondary);
	}

	/* same gold fill and dark text as .miso-btn--solid */
	.tile:hover,
	.tile:focus-visible {
		background: var(--miso-hlt-invert);
		border-color: transparent;
		color: var(--wb-on-brand);
	}

	.tile:hover :global(svg),
	.tile:focus-visible :global(svg) {
		color: var(--wb-on-brand);
	}

	.tile:hover .hint,
	.tile:focus-visible .hint {
		color: inherit;
	}

	.tile:active {
		background: var(--miso-hlt-invert-major);
	}

	.tile:focus-visible {
		outline: 2px solid var(--wb-focus);
		outline-offset: 2px;
	}
</style>
