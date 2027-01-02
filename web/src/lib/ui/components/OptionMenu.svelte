<script lang="ts">
	import { flushSync, tick } from 'svelte';
	import Menu from './Menu.svelte';
	import MenuItem from './MenuItem.svelte';
	import type { SelectOption } from './Select.svelte';

	// a longer list gets a search field on top of the list
	const searchFrom = 8;

	// The listbox of FilledSelect and FilledMultiSelect. Each time it opens, also while the closing list still fades out,
	// the search starts empty and the focus goes into the list: to the search of a long list, else to the selected or the
	// first option.
	interface Props {
		/** id of the list, for the field's aria-controls */
		id: string;
		/** id of the field's label, which names the list too */
		labelledby: string;
		/** false while the closed list fades out */
		open: boolean;
		options: SelectOption[];
		/** the option shown as selected */
		value?: string;
		/** min width in px: the width of the field */
		minWidth?: number;
		/** search field placeholder and accessible name */
		searchLabel: string;
		/** shown when the search matches nothing */
		emptyLabel: string;
		onpick: (option: SelectOption) => void;
		onclose: () => void;
	}

	let { id, labelledby, open, options, value, minWidth, searchLabel, emptyLabel, onpick, onclose }: Props = $props();

	let query = $state('');
	let search: HTMLInputElement | undefined = $state();
	let list: HTMLElement;
	let found = $derived(query.trim() ? options.filter((o) => o.label.toLowerCase().includes(query.trim().toLowerCase())) : options);

	const choices = () => [...list.querySelectorAll<HTMLElement>('[role="option"]:not(:disabled)')];

	// the panel shows only after it is measured, and a hidden element takes no focus
	async function enter() {
		await tick();
		(search ?? list.querySelector<HTMLElement>('[aria-selected="true"]:not(:disabled)') ?? choices()[0])?.focus();
	}

	$effect(() => {
		if (!open) return;
		query = '';
		void enter();
	});

	// Enter in the search picks the first match instead of submitting the form
	function onsearchkey(event: KeyboardEvent) {
		if (event.key !== 'Enter' && event.key !== 'ArrowDown') return;
		event.preventDefault();
		if (event.key === 'ArrowDown') return choices()[0]?.focus();
		const first = found.find((o) => !o.disabled);
		if (first) onpick(first);
	}

	function onlistkey(event: KeyboardEvent) {
		const all = choices();
		const at = all.indexOf(event.target as HTMLElement);
		const to = { ArrowDown: at + 1, ArrowUp: at - 1, Home: 0, End: all.length - 1 }[event.key];
		if (to === undefined) return;
		event.preventDefault();
		if (to < 0) search?.focus();
		else all[Math.min(to, all.length - 1)]?.focus();
	}

	// Escape closes the list only: the drawer or modal around it listens later, on the bubble phase.
	// Tab closes it and goes on from the field, which onclose focuses: the flush makes the closing panel inert before
	// the browser looks for the next stop.
	function onkeydown(event: KeyboardEvent) {
		if (!open || (event.key !== 'Escape' && event.key !== 'Tab')) return;
		if (event.key === 'Escape') event.stopImmediatePropagation();
		onclose();
		if (event.key === 'Tab') flushSync();
	}
</script>

<svelte:window onkeydowncapture={onkeydown} />

<Menu {minWidth} role="presentation">
	{#if options.length >= searchFrom}
		<input bind:this={search} class="miso-option-menu__search" type="text" placeholder={searchLabel} aria-label={searchLabel} bind:value={query} onkeydown={onsearchkey} />
	{/if}
	<div bind:this={list} {id} class="miso-option-menu__list miso-scroll" role="listbox" aria-labelledby={labelledby} tabindex="-1" onkeydown={onlistkey}>
		{#each found as option (option.value)}
			<MenuItem option icon={option.icon} selected={option.value === value} disabled={option.disabled} onclick={() => onpick(option)}>{option.label}</MenuItem>
		{/each}
	</div>
	{#if found.length === 0}
		<div class="miso-option-menu__empty">{emptyLabel}</div>
	{/if}
</Menu>

<style>
	/* the search and empty state follow the miso-ui FieldTypeMenu */
	.miso-option-menu__search {
		width: 100%;
		box-sizing: border-box;
		margin: 0;
		padding: 8px 10px 8px 8px;
		border: 0;
		border-bottom: 1px solid var(--miso-line-tertiary);
		border-radius: 0;
		background: transparent;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-primary);
		outline: none;
	}

	.miso-option-menu__search::placeholder {
		color: var(--miso-txt-tertiary);
	}

	.miso-option-menu__list {
		display: flex;
		flex-direction: column;
		gap: 1px;
		max-height: min(320px, 50vh);
		overflow-x: hidden;
		overflow-y: auto;
	}

	.miso-option-menu__empty {
		padding: 12px 10px;
		font: var(--miso-font-ui-13-reg);
		color: var(--miso-txt-tertiary);
		text-align: center;
	}
</style>
