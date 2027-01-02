import { beforeEach, expect, test, vi } from 'vitest';

const store = new Map<string, string>();
const working = {
	getItem: (k: string) => store.get(k) ?? null,
	setItem: (k: string, v: string) => void store.set(k, v)
};
const refusing = () => {
	throw new Error('SecurityError');
};

// a new import is a reload of the page
async function load(storage: object = working) {
	vi.resetModules();
	vi.stubGlobal('localStorage', storage);
	return import('./hiddenBanner.svelte.js');
}

beforeEach(() => store.clear());

const text = 'Enterprise license expires on Feb 1, 2027.';
// local times of the browser
const morning = new Date(2027, 0, 2, 0, 5);
const night = new Date(2027, 0, 2, 23, 55);
const nextDay = new Date(2027, 0, 3, 0, 5);

test('a banner that was put away stays hidden until the next day, also after a reload', async () => {
	const first = await load();
	expect(first.isHidden(text, morning)).toBe(false);
	first.hide(text, morning);
	expect(first.isHidden(text, night)).toBe(true);

	const again = await load();
	expect(again.isHidden(text, night)).toBe(true);
	expect(again.isHidden(text, nextDay)).toBe(false);
});

test('a banner that says something else shows at once', async () => {
	const { hide, isHidden } = await load();
	hide(text, morning);
	expect(isHidden('Enterprise license expires on Mar 1, 2027.', night)).toBe(false);
});

test('a blocked storage hides the banner for this page only', async () => {
	const blocked = { getItem: refusing, setItem: refusing };
	const first = await load(blocked);
	expect(first.isHidden(text, morning)).toBe(false);
	first.hide(text, morning);
	expect(first.isHidden(text, night)).toBe(true);
	expect((await load(blocked)).isHidden(text, night)).toBe(false);
});
