import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TerminalInput } from './input.js';

const KIB = 1024;
const encode = (s: string) => new TextEncoder().encode(s);
const decode = (parts: Uint8Array[]) => new TextDecoder('utf-8', { fatal: true }).decode(Uint8Array.from(parts.flatMap((p) => Array.from(p))));
const size = (parts: Uint8Array[]) => parts.reduce((n, p) => n + p.length, 0);

function setup(reports = true) {
	const sent: Uint8Array[] = [];
	const waiting: boolean[] = [];
	const input = new TerminalInput((d) => sent.push(d), (w) => waiting.at(-1) !== w && waiting.push(w));
	if (reports) input.taken(0);
	return { input, sent, waiting };
}

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.useRealTimers());

describe('the window', () => {
	it('sends everything at once to a gateway without reports', () => {
		const { input, sent, waiting } = setup(false);
		input.send(encode('x'.repeat(1024 * KIB)));
		expect(size(sent)).toBe(1024 * KIB);
		vi.advanceTimersByTime(60_000);
		expect(waiting.includes(true)).toBe(false);
	});
	it('holds 256 KiB, sends on as the program takes them, all in order', () => {
		const { input, sent } = setup();
		const text = Array.from({ length: 100_000 }, (_, i) => `line ${i}\n`).join('');
		input.send(encode(text));
		input.send(encode('typed later'));
		expect(size(sent)).toBe(256 * KIB);
		input.taken(40 * KIB); // one message fits, the next does not
		expect(size(sent)).toBe(288 * KIB);
		for (let i = 0; i < 100; i++) input.taken(32 * KIB);
		expect(decode(sent)).toBe(text + 'typed later');
	});
	it('counts input sent before the first report', () => {
		const { input, sent } = setup(false);
		input.send(encode('x'.repeat(256 * KIB)));
		input.taken(0);
		input.send(encode('y'));
		expect(size(sent)).toBe(256 * KIB);
	});
	it('drops the queue when the connection is over', () => {
		const { input, sent, waiting } = setup();
		input.send(encode('x'.repeat(512 * KIB)));
		vi.advanceTimersByTime(2000);
		input.stop();
		input.taken(512 * KIB);
		expect(size(sent)).toBe(256 * KIB);
		expect(waiting).toEqual([false, true, false]);
	});
});

describe('the notice', () => {
	it('comes after two seconds without progress and goes with the last byte', () => {
		const { input, waiting } = setup();
		input.send(encode('abc'));
		vi.advanceTimersByTime(1999);
		input.taken(1);
		vi.advanceTimersByTime(1999);
		expect(waiting).toEqual([false]);
		vi.advanceTimersByTime(1);
		expect(waiting).toEqual([false, true]);
		input.taken(2);
		expect(waiting).toEqual([false, true, false]);
	});
});

describe('messages', () => {
	it.each([
		['a character of two bytes', 'é', 1],
		['a character of three bytes', '€', 1],
		['a character of three bytes', '€', 2],
		['a character of four bytes', '😀', 3],
		['a cursor key', '\x1b[1;5A', 1],
		['a cursor key', '\x1b[1;5A', 5],
		['a function key', '\x1bOP', 2],
		['the end of a paste', '\x1b[201~', 4]
	])('do not end inside %s', (_, unit, inside) => {
		const { input, sent } = setup();
		const text = 'x'.repeat(32 * KIB - inside) + unit + 'y'.repeat(10);
		input.send(encode(text));
		expect(size(sent.slice(0, 1))).toBe(32 * KIB - inside);
		expect(decode(sent)).toBe(text);
	});
	it('take bytes that are no text as they are', () => {
		const { input, sent } = setup();
		input.send(new Uint8Array(100 * KIB).fill(0x80));
		expect(size(sent)).toBe(100 * KIB);
		expect(Math.max(...sent.map((s) => s.length))).toBeLessThanOrEqual(32 * KIB);
	});
});

describe('Ctrl+C from the keyboard', () => {
	const start = '\x1b[200~';
	const end = '\x1b[201~';

	it('drops nothing while nothing waits', () => {
		const { input, sent } = setup();
		input.send(encode('\x18')); // C-x C-c in emacs
		expect(input.interrupt()).toBe(false);
		expect(decode(sent)).toBe('\x18\x03');
	});
	it('goes past a full window and drops what waits', () => {
		const { input, sent } = setup();
		input.send(encode('€'.repeat(200 * KIB)));
		const before = decode(sent); // whole characters only
		expect(input.interrupt()).toBe(true);
		expect(decode(sent)).toBe(before + '\x03');
		input.taken(1024 * KIB);
		expect(decode(sent)).toBe(before + '\x03');
	});
	it('ends a paste that has begun, once', () => {
		const { input, sent } = setup();
		input.send(encode(start + 'x'.repeat(512 * KIB) + end));
		expect(input.interrupt()).toBe(true);
		expect(input.interrupt()).toBe(false);
		const got = decode(sent);
		expect(got.endsWith('x' + end + '\x03\x03')).toBe(true);
		expect(got.split(end)).toHaveLength(2);
	});
	it('ends no paste that has not begun', () => {
		const { input, sent } = setup();
		input.send(encode('x'.repeat(256 * KIB)));
		input.send(encode(start + 'dropped' + end));
		expect(input.interrupt()).toBe(true);
		expect(decode(sent)).toBe('x'.repeat(256 * KIB) + '\x03');
	});
	it('ends no paste that is over', () => {
		const { input, sent } = setup();
		const paste = start + 'x'.repeat(256 * KIB - 12) + end;
		input.send(encode(paste));
		input.send(encode('waits'));
		expect(input.interrupt()).toBe(true);
		expect(decode(sent)).toBe(paste + '\x03');
	});
	it('lets later input wait its turn', () => {
		const { input, sent } = setup();
		input.send(encode('x'.repeat(512 * KIB)));
		input.interrupt();
		input.send(encode('exit\r'));
		expect(decode(sent).endsWith('\x03')).toBe(true);
		input.taken(100 * KIB);
		expect(decode(sent).endsWith('\x03exit\r')).toBe(true);
	});
	it('is not a byte 3 in pasted text', () => {
		const { input, sent } = setup();
		const text = 'x'.repeat(300 * KIB) + '\x03' + 'y'.repeat(300 * KIB);
		input.send(encode(text));
		for (let i = 0; i < 20; i++) input.taken(32 * KIB);
		expect(decode(sent)).toBe(text);
	});
});
