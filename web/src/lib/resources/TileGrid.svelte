<script lang="ts">
	import { Icon, type IconName } from '#lib/ui/index.js';

	export interface Tile {
		value: string;
		label: string;
		icon: IconName;
	}

	interface Props {
		tiles: Tile[];
		label: string;
		/** smaller tiles, so that a long list fits a laptop screen */
		dense?: boolean;
		onpick: (value: string) => void;
	}

	let { tiles, label, dense = false, onpick }: Props = $props();
</script>

<div class={['grid', dense && 'grid--dense']} role="group" aria-label={label}>
	{#each tiles as tile (tile.value)}
		<button type="button" class="tile" title={tile.label} onclick={() => onpick(tile.value)}>
			<Icon name={tile.icon} size={32} />
			<span>{tile.label}</span>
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

	/* one height with a label of one or two lines, and the content from the top: the icons of a row stand on one line */
	.grid--dense .tile {
		justify-content: flex-start;
		min-height: 80px;
		padding: var(--miso-sp-12) var(--miso-sp-08) var(--miso-sp-04);
		gap: var(--miso-sp-04);
		line-height: 16px;
	}

	.grid--dense .tile :global(svg) {
		width: 24px;
		height: 24px;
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

	/* at most two lines, so that no label makes its row higher: the title has it whole */
	.tile span {
		display: -webkit-box;
		-webkit-box-orient: vertical;
		-webkit-line-clamp: 2;
		line-clamp: 2;
		overflow: hidden;
		max-width: 100%;
		overflow-wrap: anywhere;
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

	.tile:active {
		background: var(--miso-hlt-invert-major);
	}

	.tile:focus-visible {
		outline: 2px solid var(--wb-focus);
		outline-offset: 2px;
	}
</style>
