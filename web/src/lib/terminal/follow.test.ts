import type { Terminal } from '@xterm/xterm';
import { afterEach, expect, test, vi } from 'vitest';
import { follow } from './follow.js';

const ROWS = 50;
const ROW = 15;
const PADDING = 8;
const CONTENT = ROWS * ROW + 2 * PADDING;

afterEach(() => vi.unstubAllGlobals());

// A screen of ROWS rows in a box of 300px, as the browser runs it: a scroll position stays inside the content, and the
// scroll event of a move comes with the next frame, after whatever changed the box in between.
function watched() {
	let top = 0;
	let height = 300;
	let moved = false;
	let cursor = 0;
	let lowest = 0;
	let scrolled = () => {};
	let written = () => {};
	let resized = () => {};
	const move = (to: number) => {
		const next = Math.max(0, Math.min(to, CONTENT - height));
		moved ||= next !== top;
		top = next;
	};
	const box = {
		get scrollTop() {
			return top;
		},
		set scrollTop(to: number) {
			move(to);
		},
		get clientHeight() {
			return height;
		},
		addEventListener: (_: string, f: () => void) => (scrolled = f),
		removeEventListener: () => {}
	};
	const host = {
		parentElement: box,
		getBoundingClientRect: () => ({ top: -top }),
		querySelector: () => ({ getBoundingClientRect: () => ({ top: PADDING - top, height: ROWS * ROW }) })
	};
	const term = {
		rows: ROWS,
		buffer: {
			active: {
				baseY: 0,
				get cursorY() {
					return cursor;
				},
				getLine: (y: number) => ({ translateToString: () => (y <= lowest ? 'text' : '') })
			}
		},
		onWriteParsed: (f: () => void) => {
			written = f;
			return { dispose: () => {} };
		}
	};
	vi.stubGlobal(
		'ResizeObserver',
		class {
			constructor(f: () => void) {
				resized = f;
			}
			observe() {}
			disconnect() {}
		}
	);
	follow(term as unknown as Terminal, host as unknown as HTMLElement);
	const view = {
		box,
		/** output that ends with the cursor on the row at, the screen written down to the row low */
		write(at: number, low = at) {
			cursor = at;
			lowest = low;
			written();
		},
		/** a scroll of the person */
		scroll(to: number) {
			move(to);
			view.frame();
		},
		resize(by: number) {
			height += by;
			move(top);
		},
		/** the events of a frame: the scroll of an earlier move, then the observers of a changed size */
		frame() {
			if (moved) {
				moved = false;
				scrolled();
			}
			resized();
		},
		/** whether the row of the cursor is whole inside the box */
		shows: () => PADDING + cursor * ROW >= top && PADDING + (cursor + 1) * ROW <= top + height
	};
	return view;
}

test('a box that shrinks frame after frame while rows arrive is still followed', () => {
	const view = watched();
	view.write(ROWS - 1);
	expect(view.shows()).toBe(true);
	for (let i = 0; i < 5; i++) {
		// the window is dragged before the scroll event of the last move came
		view.resize(-20);
		view.frame();
		view.write(ROWS - 1);
		expect(view.shows(), `frame ${i}`).toBe(true);
	}
});

test('a person who scrolled up stays there, and back at the bottom is followed again', () => {
	const view = watched();
	view.write(ROWS - 1);
	view.frame();
	view.scroll(0);
	view.write(ROWS - 1);
	expect(view.box.scrollTop).toBe(0);
	view.scroll(CONTENT);
	view.resize(-100);
	view.frame();
	expect(view.shows()).toBe(true);
});

// vim, top: the whole screen is written and the cursor stands anywhere on it
test('the view of a full screen moves only when the row of the cursor is outside it', () => {
	const view = watched();
	view.write(5, ROWS - 1);
	view.frame();
	expect(view.box.scrollTop).toBe(0);
	// reading the lower rows
	view.scroll(60);
	view.write(6, ROWS - 1);
	view.frame();
	expect(view.box.scrollTop).toBe(60);
	view.write(45, ROWS - 1);
	view.frame();
	expect(view.shows()).toBe(true);
	view.write(2, ROWS - 1);
	view.frame();
	expect(view.shows()).toBe(true);
});
