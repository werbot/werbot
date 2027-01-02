<script lang="ts" module>
	import type { ClassValue } from 'svelte/elements';

	export interface Tag {
		value: string;
		label: string;
		/** person tag with letter avatar */
		avatar?: string;
		/** class on a wrapper of the tag */
		tagClass?: ClassValue;
	}
</script>

<script lang="ts">
	import type { Snippet } from 'svelte';
	import Chip from './Chip.svelte';

	// The filled field with its tags inside, shared by fields that pick and fields that type.
	interface Props {
		/** id of the control the label points at; the label itself is `{id}-label` */
		id: string;
		label: string;
		tags: Tag[];
		error?: boolean;
		/** the control takes the focus before the tags, as a field that covers them does */
		controlFirst?: boolean;
		/** accessible name of the cross of a tag */
		removeLabel: (name: string) => string;
		onremove: (value: string) => void;
		/** the control: an input or a button with the class `miso-tags__control` */
		children: Snippet;
	}

	let { id, label, tags, error = false, controlFirst = false, removeLabel, onremove, children }: Props = $props();

	let box: HTMLElement;

	const control = () => box.querySelector<HTMLElement>('.miso-tags__control')!;

	// the focus moves before the tag goes: the owner of the list may answer later
	function remove(index: number) {
		const crosses = box.querySelectorAll<HTMLElement>('.miso-chip__delete');
		(crosses[index + 1] ?? crosses[index - 1] ?? control()).focus();
		onremove(tags[index].value);
	}

	// a press on the bare field lands in its control
	function onpointerdown(event: PointerEvent) {
		if (event.target !== box) return;
		event.preventDefault();
		control().focus();
	}
</script>

<div bind:this={box} class={['miso-tags', error && 'miso-tags--error']} role="presentation" {onpointerdown}>
	{#if controlFirst}{@render children()}{/if}
	{#each tags as tag, i (tag.value)}
		<span class={['miso-tags__tag', tag.tagClass]}>
			<Chip deletable deleteLabel={removeLabel(tag.label)} avatar={tag.avatar} ondelete={() => remove(i)}>{tag.label}</Chip>
		</span>
	{/each}
	{#if !controlFirst}{@render children()}{/if}
	<label id="{id}-label" class="miso-tags__label" for={id}>{label}</label>
</div>

<style>
	/* the tags live in the field, under the floated label; the field grows by rows */
	.miso-tags {
		position: relative;
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 6px;
		width: 100%;
		min-width: 0;
		min-height: 60px;
		/* 26 under the label + one 24px tag row + 10 = the 60px of an empty field: a first tag does not grow it */
		padding: 26px 12px 10px 14px;
		box-sizing: border-box;
		border-radius: 12px;
		background: var(--miso-inp-filled);
		cursor: text;
		color: var(--miso-txt-accent);
		font: 400 1rem/20px var(--miso-font-base);
		letter-spacing: -0.02em;
		transition:
			box-shadow 0.15s ease-in-out,
			background 0.15s ease-in-out;
	}

	.miso-tags:has(:global(.miso-tags__control:focus-visible)) {
		background: var(--miso-cont-top);
		box-shadow: var(--miso-brd-focus);
	}

	.miso-tags--error {
		box-shadow: var(--miso-brd-error);
		background: var(--miso-hlt-w-easy);
	}

	.miso-tags--error:has(:global(.miso-tags__control:focus-visible)) {
		box-shadow: var(--miso-brd-error-focus);
	}

	/* :disabled comes from a parent <fieldset disabled>; a .miso-dim-fieldset dims the field already */
	.miso-tags:has(:global(.miso-tags__control:disabled)):not(:global(.miso-dim-fieldset:disabled) *) {
		opacity: 0.6;
	}

	/* only carries tagClass; the tags stay flex items of the field */
	.miso-tags__tag {
		display: contents;
	}

	/* a tag is a white pill on the gray fill, above a control that covers the field */
	.miso-tags :global(.miso-chip) {
		z-index: 1;
		max-width: 100%;
		background: var(--miso-cont-top);
		cursor: default;
	}

	.miso-tags :global(.miso-chip__text) {
		min-width: 0;
	}

	.miso-tags :global(.miso-chip__delete:focus-visible) {
		outline: 2px solid var(--miso-txt-primary);
		outline-offset: -2px;
	}

	.miso-tags :global(.miso-chip__delete:disabled) {
		display: none;
	}

	.miso-tags__label {
		position: absolute;
		top: 8px;
		left: 16px;
		max-width: calc(100% - 56px);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		font: 400 0.75rem/16px var(--miso-font-base);
		color: var(--miso-txt-tertiary);
		pointer-events: none;
	}
</style>
