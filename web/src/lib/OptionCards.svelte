<script lang="ts">
	import { Icon } from '#lib/ui/index.js';

	// one choice of a few, each with its own explanation: a radio group drawn as cards
	type Option = { value: string; label: string; description?: string };
	let { options, value = $bindable(), name }: { options: Option[]; value: string; name: string } = $props();
</script>

<div class="opts">
	{#each options as o (o.value)}
		<label class={['opt', value === o.value && 'opt--on']}>
			<input class="opt__input" type="radio" {name} value={o.value} bind:group={value} />
			<span class="opt__dot"><Icon name={value === o.value ? 'input-circle-solid-select' : 'input-circle-blank'} size={20} /></span>
			<span class="opt__text">
				<span class="opt__label">{o.label}</span>
				{#if o.description}<span class="opt__desc">{o.description}</span>{/if}
			</span>
		</label>
	{/each}
</div>

<style>
	.opts {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
		gap: var(--miso-sp-12);
	}

	.opt {
		position: relative;
		display: flex;
		align-items: flex-start;
		gap: var(--miso-sp-08);
		padding: 12px 14px;
		border-radius: var(--miso-radius-12);
		box-shadow: inset 0 0 0 1px var(--miso-line-secondary);
		cursor: pointer;
		transition: box-shadow 0.15s ease;
	}

	.opt:hover {
		box-shadow: inset 0 0 0 1px var(--miso-line-primary);
	}

	.opt--on,
	.opt--on:hover {
		box-shadow: inset 0 0 0 2px var(--miso-txt-primary);
	}

	.opt:has(.opt__input:focus-visible) {
		outline: 2px solid var(--miso-txt-primary);
		outline-offset: 2px;
	}

	/* the native radio keeps keyboard and screen reader support; the icon draws it */
	.opt__input {
		position: absolute;
		opacity: 0;
		pointer-events: none;
	}

	.opt__dot {
		display: inline-flex;
		flex-shrink: 0;
		color: var(--miso-txt-primary);
	}

	.opt__text {
		display: flex;
		flex-direction: column;
		gap: 2px;
	}

	.opt__label {
		font: var(--miso-font-ui-14-semi);
		color: var(--miso-txt-primary);
	}

	.opt__desc {
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-secondary);
	}
</style>
