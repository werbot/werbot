import type { Terminal } from '@xterm/xterm';

/**
 * Scrolls the box around host, the element of a terminal that has more rows than fit, to the newest of them while the
 * person has not scrolled up: to the lowest row written to, but never past the row of the cursor. A screen that is not
 * full yet so stays at its top. Returns the end of it.
 */
export function follow(term: Terminal, host: HTMLElement): () => void {
	const box = host.parentElement!;
	let following = true;
	const target = () => {
		const screen = host.querySelector('.xterm-screen')!.getBoundingClientRect();
		const row = screen.height / term.rows;
		const padding = screen.top - host.getBoundingClientRect().top;
		const { baseY, cursorY } = term.buffer.active;
		let last = term.rows - 1;
		while (last > cursorY && !term.buffer.active.getLine(baseY + last)?.translateToString(true)) last--;
		return Math.max(0, Math.min((last + 1) * row + 2 * padding - box.clientHeight, cursorY * row));
	};
	const keep = () => {
		if (following) box.scrollTop = target();
	};
	// asked of the place now, not of the one set last: a box that grows moves the scroll by itself
	const scrolled = () => (following = box.scrollTop >= target() - 2);
	box.addEventListener('scroll', scrolled);
	const written = term.onWriteParsed(keep);
	const resized = new ResizeObserver(keep);
	resized.observe(host);
	resized.observe(box);
	return () => {
		box.removeEventListener('scroll', scrolled);
		written.dispose();
		resized.disconnect();
	};
}
