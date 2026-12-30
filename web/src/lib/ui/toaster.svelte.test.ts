import { expect, test, vi } from 'vitest';
import { drawerInset, holdDrawer, toast, toasts } from './toaster.svelte.js';

test('toasts keep clear of the newest open right drawer', () => {
	expect(drawerInset()).toBe(0);
	const outer = holdDrawer(560);
	expect(drawerInset()).toBe(560);
	const inner = holdDrawer(400);
	expect(drawerInset()).toBe(400);
	outer(); // closing out of order keeps the one still open
	expect(drawerInset()).toBe(400);
	inner();
	expect(drawerInset()).toBe(0);
});

test('a toast stays long enough to be read: a short one as before, a long one longer', () => {
	vi.useFakeTimers();
	toast({ text: 'Saved' });
	toast({ text: 'x'.repeat(200) });
	toast({ text: 'y'.repeat(200), duration: 1000 });
	const left = () => toasts.map((t) => t.text?.[0]);
	vi.advanceTimersByTime(1000);
	expect(left()).toEqual(['S', 'x']);
	vi.advanceTimersByTime(3999);
	expect(left()).toEqual(['S', 'x']);
	vi.advanceTimersByTime(1);
	expect(left()).toEqual(['x']);
	vi.advanceTimersByTime(12_000 - 5000 - 1);
	expect(left()).toEqual(['x']);
	vi.advanceTimersByTime(1);
	expect(left()).toEqual([]);
	vi.useRealTimers();
});
