import { describe, expect, it } from 'vitest';
import { lastPage, pageHref, pageItems, pageParam } from './pager.js';

describe('pageItems', () => {
	it('lists every page when they fit', () => {
		expect(pageItems(1, 1)).toEqual([1]);
		expect(pageItems(2, 3)).toEqual([1, 2, 3]);
		expect(pageItems(1, 5)).toEqual([1, 2, 3, 4, 5]);
	});
	it('collapses the far pages into gaps', () => {
		expect(pageItems(1, 20)).toEqual([1, 2, 3, 4, 5, 0, 20]);
		expect(pageItems(10, 20)).toEqual([1, 0, 9, 10, 11, 0, 20]);
		expect(pageItems(20, 20)).toEqual([1, 0, 16, 17, 18, 19, 20]);
	});
	it('never hides a single page behind a gap', () => {
		expect(pageItems(4, 20)).toEqual([1, 2, 3, 4, 5, 0, 20]);
		expect(pageItems(5, 7)).toEqual([1, 2, 3, 4, 5, 6, 7]);
	});
});

describe('pageParam and pageHref', () => {
	it('reads a page and falls back to 1', () => {
		expect(pageParam(new URL('http://x/a?page=3'))).toBe(3);
		for (const q of ['', '?page=0', '?page=-2', '?page=x', '?page=1.5']) expect(pageParam(new URL(`http://x/a${q}`))).toBe(1);
	});
	it('keeps the other parameters', () => {
		const u = new URL('http://x/activity/audit?action=session&page=4');
		expect(pageHref(u, 2)).toBe('/activity/audit?action=session&page=2');
		expect(pageHref(u, 1)).toBe('/activity/audit?action=session');
	});
});

describe('lastPage', () => {
	it('counts the pages of a total', () => {
		expect(lastPage({ total: 0 }, 1)).toBe(1);
		expect(lastPage({ total: 101 }, 1)).toBe(3);
		expect(lastPage({ total: 100, size: 10 }, 1)).toBe(10);
	});
	it('without a total, reaches the next page the server names', () => {
		expect(lastPage({ next: 3 }, 2)).toBe(3);
		expect(lastPage({ next: 0 }, 2)).toBe(2);
	});
});
