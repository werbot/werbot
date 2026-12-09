import { expect, test } from 'vitest';
import { rows } from './fieldRows.js';

test('rows pairs consecutive half fields; other fields and a lone half field get a row of their own', () => {
	const f = (key: string, half?: boolean) => ({ key, half });
	const keys = (list: { key: string; half?: boolean }[]) => rows(list).map((r) => r.map((x) => x.key).join('|'));
	expect(keys([f('url'), f('a', true), f('b', true), f('c', true), f('d'), f('e', true), f('g', true)])).toEqual(['url', 'a|b', 'c', 'd', 'e|g']);
	expect(keys([])).toEqual([]);
});
