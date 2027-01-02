// The keyboard in Modal and Drawer. One window has it, the one opened last: the focus goes into it, Tab stays
// inside, Escape closes it alone, and on closing the focus goes back to what opened it.
// A window may say where its focus starts: `data-focus-first`; or where it never does: `data-acts`, a control
// that changes something at once, or a block that holds such controls.
import { tick } from 'svelte';

interface Held {
	panel: HTMLElement;
	close: () => void;
	opener?: HTMLElement;
}

const stack: Held[] = [];
/** what had the focus last: for an item of a list or menu, which goes away, the button of that list */
let last: HTMLElement | undefined;

if (typeof document !== 'undefined') {
	// a click on something that takes no focus, or a browser that focuses no button on a click: nothing opened it
	document.addEventListener('pointerdown', () => (last = undefined), true);
	document.addEventListener(
		'focusin',
		(e) => {
			const target = e.target as HTMLElement;
			const button = target.closest('.miso-dropdown__panel') && target.closest('.miso-dropdown')?.querySelector<HTMLElement>('button');
			last = button || target;
		},
		true
	);
}

const focusable = 'a[href], button, input:not([type="hidden"]), select, textarea, summary, [tabindex]';
const field = 'input:not([type="file"]), textarea, select, [role="combobox"]';
const footer = '.miso-modal__buttons, .miso-drawer__footer';
// what changes nothing in a footer: Cancel and Close wear the plain graphite look
const dismiss = '.miso-btn--g.miso-btn--plain';

// what Tab stops at, in order
function stops(panel: HTMLElement) {
	return [...panel.querySelectorAll<HTMLElement>(focusable)].filter((el) => {
		if (el.tabIndex < 0 || el.matches(':disabled') || el.closest('[inert]') || !el.checkVisibility({ visibilityProperty: true })) return false;
		// a radio group has one stop, its checked button
		const radio = el as HTMLInputElement;
		return radio.type !== 'radio' || radio.checked || !panel.querySelector(`input[name="${CSS.escape(radio.name)}"]:checked`);
	});
}

// an Enter or Space held or repeated must change nothing: no `data-acts`, and in a footer only Cancel and Close
const startable = (el: HTMLElement) => !el.closest('[data-acts], [data-dialog-chrome]') && (!el.closest(footer) || el.matches(dismiss));

// the marked one, else the first field, else the first button or link; else the Close of the header
function first(panel: HTMLElement) {
	const all = stops(panel);
	const body = all.filter(startable);
	return (
		all.find((el) => el.matches('[data-focus-first]')) ??
		body.find((el) => el.matches(field)) ??
		body[0] ??
		all.find((el) => el.matches('[data-dialog-chrome] button'))
	);
}

function onkeydown(event: KeyboardEvent) {
	const top = stack.at(-1);
	if (!top) return;
	if (event.key === 'Escape') {
		// a list or menu open inside closes first, by itself
		if (!top.panel.querySelector('.miso-dropdown__panel:not([inert])')) top.close();
	} else if (event.key === 'Tab' && !event.defaultPrevented) {
		const all = stops(top.panel);
		const at = all.indexOf(document.activeElement as HTMLElement);
		const round = event.shiftKey ? at <= 0 : at < 0 || at === all.length - 1;
		if (!round) return;
		event.preventDefault();
		all.at(event.shiftKey ? -1 : 0)?.focus();
	}
}

/** Gives the keyboard to an open window; the returned function takes it back. */
export function holdFocus(panel: HTMLElement, close: () => void): () => void {
	// a button that has the focus already gets none from the click that opens: then it is the active element
	const active = document.activeElement as HTMLElement;
	const from = last ?? (active === document.body ? undefined : active);
	const held: Held = { panel, close, opener: from && !panel.contains(from) ? from : undefined };
	if (!stack.length) window.addEventListener('keydown', onkeydown);
	stack.push(held);

	let inside: HTMLElement | undefined;
	let placed: HTMLElement | undefined;
	let touched = false;
	const place = () => (placed = first(panel))?.focus();
	const onfocus = (e: FocusEvent) => (inside = e.target as HTMLElement);
	const touch = () => (touched = true);
	panel.addEventListener('focusin', onfocus);
	panel.addEventListener('pointerdown', touch, true);
	panel.addEventListener('keydown', touch, true);

	// once the content of the window has mounted; what focused itself keeps the focus
	void tick().then(() => {
		if (stack.includes(held) && !panel.contains(document.activeElement)) place();
	});

	const observer = new MutationObserver(() => {
		if (stack.at(-1) !== held) return;
		// what had the focus is gone: a step of a wizard, a list that has closed
		if (inside && !inside.isConnected && document.activeElement === document.body) {
			if (last?.isConnected && panel.contains(last)) last.focus();
			else place();
			// nothing was chosen yet and the fields have arrived after the window
		} else if (!touched && document.activeElement === placed) place();
	});
	observer.observe(panel, { childList: true, subtree: true });

	return () => {
		observer.disconnect();
		panel.removeEventListener('focusin', onfocus);
		panel.removeEventListener('pointerdown', touch, true);
		panel.removeEventListener('keydown', touch, true);
		const at = stack.indexOf(held);
		stack.splice(at, 1);
		if (!stack.length) window.removeEventListener('keydown', onkeydown);
		const above = stack[at];
		// a window that closes under another one hands its opener on
		if (above) {
			if (above.opener && panel.contains(above.opener)) above.opener = held.opener;
		} else if (held.opener?.isConnected && (document.activeElement === document.body || panel.contains(document.activeElement))) {
			held.opener.focus({ preventScroll: true });
		}
	};
}
