import { describe, expect, it } from 'vitest';
import { crlf } from './cast.js';

describe('crlf', () => {
	it('adds a carriage return to output line feeds only', () => {
		const cast = ['{"version":2,"width":80,"height":24}', '[1.5,"o","a\\nb\\r\\nc\\n"]', '[2,"i","x\\n"]', ''].join('\n');
		expect(crlf(cast)).toBe(['{"version":2,"width":80,"height":24}', '[1.5,"o","a\\r\\nb\\r\\nc\\r\\n"]', '[2,"i","x\\n"]', ''].join('\n'));
	});

	it('keeps a line it cannot parse', () => {
		expect(crlf('{}\nnot json')).toBe('{}\nnot json');
	});
});
