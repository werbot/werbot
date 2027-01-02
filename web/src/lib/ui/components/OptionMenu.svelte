<script lang="ts">
	import Menu from './Menu.svelte';
	import MenuItem from './MenuItem.svelte';
	import type { SelectOption } from './Select.svelte';

	// a longer list gets a search field on top of the menu
	const searchFrom = 8;

	// The menu of FilledSelect and FilledMultiSelect: lives only while its Dropdown is open,
	// so the search always starts empty and the Escape listener runs only for an open menu.
	interface Props {
		/** id of the list, for the field's aria-controls */
		id?: string;
		options: SelectOption[];
		/** the option shown as selected */
		value?: string;
		/** menu min width in px: the width of the field */
		minWidth?: number;
		/** search field placeholder and accessible name */
		searchLabel: string;
		/** shown when the search matches nothing */
		emptyLabel: string;
		onpick: (option: SelectOption) => void;
		onclose: () => void;
	}

	let { id, options, value, minWidth, searchLabel, emptyLabel, onpick, onclose }: Props = $props();

	let query = $state('');
	let found = $derived(query.trim() ? options.filter((o) => o.label.toLowerCase().includes(query.trim().toLowerCase())) : options);

	// Enter in the search picks the first match instead of submitting the form
	function onsearchkey(event: KeyboardEvent) {
		if (event.key !== 'Enter') return;
		event.preventDefault();
		const first = found.find((o) => !o.disabled);
		if (first) onpick(first);
	}

	// Escape closes the menu only: the drawer or modal around it listens later, on the bubble phase.
	function onkeydown(event: KeyboardEvent) {
		if (event.key !== 'Escape') return;
		event.stopImmediatePropagation();
		onclose();
	}
</script>

<svelte:window onkeydowncapture={onkeydown} />

<Menu {minWidth}>
	{#if options.length >= searchFrom}
		<!-- an opened long list is for searching: the field takes the focus -->
		<input class="miso-option-menu__search" type="text" placeholder={searchLabel} aria-label={searchLabel} bind:value={query} onkeydown={onsearchkey} {@attach (el) => el.focus()} />
	{/if}
	<div {id} class="miso-option-menu__list miso-scroll">
		{#each found as option (option.value)}
			<MenuItem icon={option.icon} selected={option.value === value} disabled={option.disabled} onclick={() => onpick(option)}>{option.label}</MenuItem>
		{:else}
			<div class="miso-option-menu__empty">{emptyLabel}</div>
		{/each}
	</div>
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
