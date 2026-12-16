import { expect, test } from 'vitest';
import { drawerInset, holdDrawer } from './toaster.svelte.js';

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
