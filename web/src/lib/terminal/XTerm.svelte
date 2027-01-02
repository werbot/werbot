<script lang="ts">
	import { untrack } from 'svelte';
	import { Terminal } from '@xterm/xterm';
	import { FitAddon } from '@xterm/addon-fit';
	import '@xterm/xterm/css/xterm.css';
	import { follow } from './follow.js';
	import { pastedText } from './input.js';

	interface Props {
		/** no keyboard input (live view) */
		readonly?: boolean;
		/** follow the container size and report it through onresize */
		fit?: boolean;
		ondata?: (d: Uint8Array<ArrayBuffer>) => void;
		/** Ctrl+C pressed on the keyboard; the same byte in text that a software keyboard inserts goes to ondata */
		oninterrupt?: () => void;
		onresize?: (cols: number, rows: number) => void;
	}

	let { readonly = false, fit = false, ondata, oninterrupt, onresize }: Props = $props();

	let term: Terminal | undefined;
	const encoder = new TextEncoder();
	const CTRL_C = '\x03';

	export function write(d: Uint8Array) {
		term?.write(d);
	}

	export function resize(cols: number, rows: number) {
		term?.resize(cols, rows);
	}

	export function reset() {
		term?.reset();
	}

	// every paste of the browser is this event, before xterm sees it; keys and the terminal's own answers are not
	function onpaste(e: ClipboardEvent) {
		if (!e.clipboardData) return;
		e.preventDefault();
		e.stopPropagation();
		term?.paste(pastedText(e.clipboardData.getData('text/plain')));
	}

	// untracked: state the callbacks read (a parent's onresize) must not recreate the terminal and wipe its screen
	function mount(el: HTMLElement) {
		return untrack(() => {
			const t = new Terminal({ disableStdin: readonly, cursorBlink: !readonly, fontFamily: 'ui-monospace, Menlo, Consolas, monospace', fontSize: 13 });
			term = t;
			t.open(el);
			let pressed = ''; // a key comes before its data, inserted text has none
			t.onKey((e) => (pressed = e.key));
			t.onData((s) => {
				if (s === CTRL_C && pressed === s) oninterrupt?.();
				else ondata?.(encoder.encode(s));
				pressed = '';
			});
			t.onResize(({ cols, rows }) => onresize?.(cols, rows));
			let stop: () => void;
			if (fit) {
				const addon = new FitAddon();
				t.loadAddon(addon);
				addon.fit();
				const observer = new ResizeObserver(() => addon.fit());
				observer.observe(el);
				stop = () => observer.disconnect();
			} else stop = follow(t, el);
			onresize?.(t.cols, t.rows);
			return () => {
				stop();
				t.dispose();
				term = undefined;
			};
		});
	}
</script>

<div class={['xterm-host', !fit && 'xterm-host--server']} data-testid="xterm" onpastecapture={onpaste} {@attach mount}></div>

<style>
	.xterm-host {
		width: 100%;
		height: 100%;
		min-height: 0;
		box-sizing: border-box;
		background: #000;
		border-radius: var(--miso-radius-08);
		overflow: hidden;
	}

	/* the padding is the terminal's: the fit takes it off the height of the host, a padding of the host it counts as room */
	.xterm-host :global(.xterm) {
		padding: var(--miso-sp-08);
	}

	/* without fit the server sets rows and columns: the host grows with them, and the box around it scrolls */
	.xterm-host--server {
		width: max-content;
		min-width: 100%;
		height: auto;
		min-height: 100%;
	}
</style>
