<script lang="ts">
	import { fade, scale } from 'svelte/transition';
	import { cubicOut } from 'svelte/easing';
	import type { Snippet } from 'svelte';
	import Button from './Button.svelte';
	import { holdFocus } from '../dialogFocus.js';

	interface Props {
		open?: boolean;
		title?: string;
		/** small text in the line of the title, such as where in a wizard this is; cut when it does not fit */
		subtitle?: string;
		/** modal width in px */
		width?: number;
		/** remove default body paddings (for custom layouts) */
		plain?: boolean;
		/** footer actions snippet */
		footer?: Snippet;
		children?: Snippet;
		onclose?: () => void;
	}

	let {
		open = $bindable(false),
		title,
		subtitle,
		width = 520,
		plain = false,
		footer,
		children,
		onclose
	}: Props = $props();

	const id = $props.id();
	let panel = $state<HTMLElement>();
	const shown = $derived(open);

	function close() {
		open = false;
		onclose?.();
	}

	function onBackdropClick(event: MouseEvent) {
		if (event.target === event.currentTarget) {
			close();
		}
	}

	$effect(() => {
		if (shown && panel) return holdFocus(panel, close);
	});
</script>

{#if open}
	<!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
	<div class="miso-modal-overlay" transition:fade={{ duration: 200 }} onclick={onBackdropClick}>
		<div
			bind:this={panel}
			class="miso-modal"
			style:width="{width}px"
			transition:scale={{ start: 0.97, duration: 180, easing: cubicOut }}
			role="dialog"
			aria-modal="true"
			aria-label={title}
			aria-describedby={subtitle === undefined ? undefined : `${id}-subtitle`}
		>
			{#if title}
				<div class="miso-modal__header" data-dialog-chrome>
					<div class="miso-modal__title">{title}</div>
					{#if subtitle !== undefined}
						<!-- in the document before it has text, so a screen reader announces the change -->
						<div class="miso-modal__subtitle" id="{id}-subtitle" aria-live="polite" title={subtitle}>{subtitle}</div>
					{/if}
					<Button
						type="button"
						scheme="g"
						variant="ghost"
						size={36}
						icon="close"
						onclick={close}
						aria-label="Close"
					/>
				</div>
			{/if}
			<div class={['miso-modal__content', 'miso-scroll', plain && 'miso-modal__content--plain']}>
				{@render children?.()}
			</div>
			{#if footer}
				<div class="miso-modal__buttons">
					{@render footer()}
				</div>
			{/if}
		</div>
	</div>
{/if}

<style>
	/* 1:1 with the original .modal__overlay: top-aligned, 13vh offset */
	.miso-modal-overlay {
		position: fixed;
		inset: 0;
		z-index: var(--miso-z-modal);
		display: flex;
		align-items: flex-start;
		justify-content: center;
		padding: 13vh 16px;
		background: var(--miso-overlay);
		transition: background 0.2s ease-out;
	}

	/* 1:1 with the original .modal */
	.miso-modal {
		position: relative;
		display: flex;
		flex-direction: column;
		flex-shrink: 0;
		max-width: 100%;
		max-height: 74vh;
		border-radius: 16px;
		background: var(--miso-cont-top);
		box-shadow: var(--miso-shadow-mod-major);
		overflow: hidden;
		text-align: left;
		font: 12px/20px var(--miso-font-base);
		color: var(--miso-txt-primary);
		pointer-events: auto;
	}

	/* .modal__header{padding:8px 16px 0;gap:12px} */
	.miso-modal__header {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 12px;
		padding: 8px 16px 0;
		flex-shrink: 0;
	}

	/* .modal__header>.in{padding:8px 0 8px 12px;font:22/28 bold;height:36px} */
	.miso-modal__title {
		display: flex;
		align-items: center;
		align-self: stretch;
		height: 36px;
		min-width: 0;
		padding: 8px 0 8px 12px;
		font: var(--miso-font-ui-22-bold);
		color: var(--miso-txt-accent);
		white-space: nowrap;
		overflow: hidden;
		text-overflow: ellipsis;
	}

	/* takes the rest of the line, so the title is never the one to give way */
	.miso-modal__subtitle {
		flex: 1 1 0;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		font: var(--miso-font-ui-12-reg);
		color: var(--miso-txt-tertiary);
	}

	/* .modal__content + .modal__content__block{padding:12px 28px} */
	.miso-modal__content {
		flex: 1 1 auto;
		min-height: 0;
		padding: 12px 28px;
		overflow: auto;
		font: var(--miso-font-txt-13-reg);
		color: var(--miso-txt-primary);
	}

	.miso-modal__content--plain {
		padding: 0;
	}

	/* one look in every window: grey, a fine line above, the buttons at the right */
	.miso-modal__buttons {
		display: flex;
		flex-wrap: wrap;
		justify-content: flex-end;
		align-items: center;
		gap: 12px;
		padding: 12px 28px;
		flex-shrink: 0;
		border-top: 1px solid var(--miso-line-tertiary);
		background: var(--miso-cont-low);
	}

	/* a narrow phone: less between and beside the buttons, so that two long ones stay on one line and the window
	   does not grow */
	@media (max-width: 389px) {
		.miso-modal__buttons {
			gap: 8px;
			padding-inline: 12px;
		}
	}

	/* a footer whose buttons are all gone is no footer */
	.miso-modal__buttons:not(:has(*)) {
		display: none;
	}
</style>
