import type { Terminal } from '@xterm/xterm';

/**
 * Scrolls the box around host, the element of a terminal that has more rows than fit, to the newest of them while the
 * person has not scrolled up. It moves only when the row of the cursor is out of sight: to the lowest row written to,
 * but never past the row of the cursor. A screen that is not full yet so stays at its top. Returns the end of it.
 */
export function follow(term: Terminal, host: HTMLElement): () => void {
	const box = host.parentElement!;
	let following = true;
	/** where the box stood at its last move, of follow or of the person */
	let stood = 0;
	/** the ends of the row of the cursor in the box, and where to scroll for it */
	const measure = () => {
		const screen = host.querySelector('.xterm-screen')!.getBoundingClientRect();
		const row = screen.height / term.rows;
		const padding = screen.top - host.getBoundingClientRect().top;
		const { baseY, cursorY } = term.buffer.active;
		let last = term.rows - 1;
		while (last > cursorY && !term.buffer.active.getLine(baseY + last)?.translateToString(true)) last--;
		const top = padding + cursorY * row;
		const target = Math.max(0, Math.min((last + 1) * row + 2 * padding - box.clientHeight, cursorY * row));
		return { top, bottom: top + row, target };
	};
	const keep = () => {
		if (!following) return;
		const { top, bottom, target } = measure();
		// a full screen program has its cursor anywhere: a view that shows it is left where the person reads
		if (top >= box.scrollTop && bottom <= box.scrollTop + box.clientHeight) return;
		box.scrollTop = target;
		stood = box.scrollTop;
	};
	// The scroll event comes a frame after its move, and the box may have shrunk by then: a box that stands where it was
	// put, short of the new target, was not scrolled up. One that grows moves up by itself, and ends at the target.
	const scrolled = () => {
		const at = box.scrollTop;
		if (at >= measure().target - 2) following = true;
		else if (at < stood - 1) following = false;
		stood = at;
	};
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
