// @vitest-environment vitest-effects
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { flushSync } from 'svelte';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { GetSessionResponseSchema, type GetSessionResponse } from '#lib/gen/werbot/v1/auth_pb.js';
import { liveBanners } from './banners.svelte.js';

const at = (t: string) => new Date(`2026-12-01T${t}:00Z`);
const session = (...list: [string, string][]) =>
	create(GetSessionResponseSchema, { supportAccess: list.map(([requestId, end]) => ({ requestId, expiresAt: timestampFromDate(at(end)) })) });
const minute = 60_000;

beforeEach(() => vi.useFakeTimers({ now: at('10:00') }));
afterEach(() => vi.useRealTimers());

// the banners of a layout whose session is `loaded`, with a server that answers ask
function mounted(loaded: () => GetSessionResponse, ask: () => Promise<GetSessionResponse>, run: (shown: () => string[]) => Promise<void>) {
	let banners!: ReturnType<typeof liveBanners>;
	const cleanup = $effect.root(() => {
		banners = liveBanners(loaded, ask);
	});
	// without effects every test below would pass empty-handed
	expect(banners).toBeDefined();
	return run(() => (flushSync(), banners.list.map((b) => b.id))).finally(cleanup);
}
// the answer of a call that was made has arrived
const pass = async (ms: number) => {
	await vi.advanceTimersByTimeAsync(ms);
	flushSync();
};

test('when an access is over by the local clock the server is asked, and its answer shows', async () => {
	const s = session(['b', '11:00'], ['a', '12:00']);
	const ask = vi.fn().mockResolvedValue(session(['a', '12:00']));
	await mounted(() => s, ask, async (shown) => {
		expect(shown()).toEqual(['b', 'a']);
		await pass(60 * minute - 1);
		expect(ask).not.toHaveBeenCalled();
		await pass(1);
		expect(ask).toHaveBeenCalledTimes(1);
		expect(shown()).toEqual(['a']);
		ask.mockResolvedValue(session());
		await pass(60 * minute);
		expect(ask).toHaveBeenCalledTimes(2);
		expect(shown()).toEqual([]);
		await pass(10 * minute);
		expect(ask).toHaveBeenCalledTimes(2);
	});
});

test('a clock that is ahead hides nothing, and the question is repeated once a minute at most', async () => {
	// by the local clock both are over; the server says that they go on
	const still = () => session(['b', '07:00'], ['a', '08:00']);
	const s = still();
	const ask = vi.fn(async () => still());
	await mounted(() => s, ask, async (shown) => {
		expect(shown()).toEqual(['b', 'a']);
		await pass(0);
		expect(ask).toHaveBeenCalledTimes(1);
		await pass(minute - 1);
		expect(ask).toHaveBeenCalledTimes(1);
		await pass(1);
		expect(ask).toHaveBeenCalledTimes(2);
		await pass(5 * minute);
		expect(ask).toHaveBeenCalledTimes(7);
		expect(shown()).toEqual(['b', 'a']);
		ask.mockImplementation(async () => session());
		await pass(minute);
		expect(shown()).toEqual([]);
	});
});

test('a clock that is behind keeps the banner until it asks', async () => {
	vi.setSystemTime(at('09:00'));
	const s = session(['a', '10:00']);
	const ask = vi.fn().mockResolvedValue(session());
	await mounted(() => s, ask, async (shown) => {
		await pass(59 * minute);
		expect(shown()).toEqual(['a']);
		expect(ask).not.toHaveBeenCalled();
		await pass(minute);
		expect(shown()).toEqual([]);
	});
});

test('a question that fails keeps the banner and is asked again after a minute', async () => {
	const s = session(['a', '10:01']);
	const ask = vi.fn().mockRejectedValue(new Error('down'));
	await mounted(() => s, ask, async (shown) => {
		await pass(minute);
		expect([shown(), ask.mock.calls.length]).toEqual([['a'], 1]);
		await pass(minute);
		expect([shown(), ask.mock.calls.length]).toEqual([['a'], 2]);
		ask.mockResolvedValue(session());
		await pass(minute);
		expect(shown()).toEqual([]);
	});
});

test('a session that the layout loads again replaces the answer', async () => {
	let loaded = $state.raw(session(['a', '11:00']));
	const ask = vi.fn();
	await mounted(() => loaded, ask, async (shown) => {
		expect(shown()).toEqual(['a']);
		loaded = session(['c', '12:00']);
		expect(shown()).toEqual(['c']);
		loaded = session();
		expect(shown()).toEqual([]);
		await pass(120 * minute);
		expect(ask).not.toHaveBeenCalled();
	});
});

test('a late answer does not replace a session that the layout loaded since', async () => {
	let loaded = $state.raw(session(['a', '10:01']));
	let answer!: (s: GetSessionResponse) => void;
	const ask = vi.fn(() => new Promise<GetSessionResponse>((ok) => (answer = ok)));
	await mounted(() => loaded, ask, async (shown) => {
		expect(shown()).toEqual(['a']);
		await pass(minute);
		expect(ask).toHaveBeenCalledTimes(1);
		// an owner approves another request: the layout loads the session with both
		loaded = session(['a', '10:01'], ['c', '12:00']);
		expect(shown()).toEqual(['a', 'c']);
		answer(session());
		await pass(0);
		expect(shown()).toEqual(['a', 'c']);
	});
});

test('an answer that is older than one that came does not replace it', async () => {
	const s = session(['a', '10:01']);
	const answers: ((s: GetSessionResponse) => void)[] = [];
	const ask = vi.fn(() => new Promise<GetSessionResponse>((ok) => answers.push(ok)));
	await mounted(() => s, ask, async (shown) => {
		expect(shown()).toEqual(['a']);
		await pass(2 * minute);
		expect(ask).toHaveBeenCalledTimes(2);
		answers[1](session());
		await pass(0);
		expect(shown()).toEqual([]);
		answers[0](session(['a', '10:01']));
		await pass(0);
		expect(shown()).toEqual([]);
	});
});

test('a clock far behind does not turn the wait into a loop', async () => {
	vi.setSystemTime(new Date('2026-01-01T00:00:00Z'));
	const s = session(['a', '10:00']);
	const ask = vi.fn();
	await mounted(() => s, ask, async (shown) => {
		await pass(minute);
		expect([shown(), ask.mock.calls.length]).toEqual([['a'], 0]);
	});
});
