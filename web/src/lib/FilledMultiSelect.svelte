<script lang="ts">
	import { Dropdown, Icon, OptionMenu, TagBox, type SelectOption, type Tag } from '#lib/ui/index.js';
	import { m } from '#lib/paraglide/messages.js';

	/** Picks several of a list: the picked ones are tags inside the field. */
	interface Props {
		label: string;
		options: (SelectOption & Pick<Tag, 'avatar' | 'tagClass'>)[];
		/** values of the picked options, in the order they were picked; a value without an option shows as is */
		value?: string[];
	}

	let { label, options, value = $bindable([]) }: Props = $props();

	const id = $props.id();
	let open = $state(false);
	let width = $state(0);
	let opener: HTMLButtonElement | undefined = $state();

	// a picked option leaves the list: it is a tag in the field now
	const left = $derived(options.filter((o) => !value.includes(o.value)));
	const tags = $derived(value.map((v) => options.find((o) => o.value === v) ?? { value: v, label: v }));

	// the list held the focus: it goes back to the field
	function close() {
		open = false;
		opener?.focus();
	}

	function pick(option: SelectOption) {
		close();
		value = [...value, option.value];
	}

	// Enter and Space press the button by themselves
	function onkeydown(event: KeyboardEvent, toggle: () => void) {
		if (event.key !== 'ArrowDown' || open) return;
		event.preventDefault();
		toggle();
	}
</script>

<div class="fms" bind:clientWidth={width}>
	<Dropdown bind:open>
		{#snippet trigger({ toggle })}
			<TagBox {id} {label} {tags} controlFirst removeLabel={(name) => m.common_remove_named({ name })} onremove={(gone) => (value = value.filter((v) => v !== gone))}>
				<!-- covers the field under the tags; a button, so a disabled fieldset turns it off -->
				<button
					{id}
					bind:this={opener}
					type="button"
					class="miso-tags__control fms__opener"
					role="combobox"
					aria-haspopup="listbox"
					aria-expanded={open}
					aria-controls={open ? `${id}-list` : undefined}
					aria-labelledby="{id}-label"
					aria-describedby="{id}-picked"
					onclick={toggle}
					onkeydown={(event) => onkeydown(event, toggle)}
				></button>
				<span class="fms__chevron"><Icon name="chevron-down" size={16} /></span>
				<span id="{id}-picked" hidden>{tags.map((t) => t.label).join(', ')}</span>
			</TagBox>
		{/snippet}
		<OptionMenu id="{id}-list" labelledby="{id}-label" {open} options={left} minWidth={width} searchLabel={m.common_find()} emptyLabel={m.common_nothing_found()} onpick={pick} onclose={close} />
	</Dropdown>
</div>

<style>
	.fms,
	.fms :global(.miso-dropdown) {
		position: relative;
		display: flex;
		width: 100%;
		min-width: 0;
	}

	/* room for the chevron */
	.fms :global(.miso-tags) {
		padding-right: 40px;
	}

	.fms__opener {
		position: absolute;
		inset: 0;
		width: 100%;
		padding: 0;
		border: 0;
		border-radius: inherit;
		background: transparent;
		cursor: pointer;
		outline: none;
	}

	.fms__opener:disabled {
		cursor: default;
	}

	.fms__chevron {
		position: absolute;
		top: 22px;
		right: 12px;
		display: inline-flex;
		color: var(--miso-txt-tertiary);
		pointer-events: none;
	}
</style>
