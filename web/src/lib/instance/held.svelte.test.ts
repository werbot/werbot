// @vitest-environment vitest-effects
import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { flushSync } from 'svelte';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { OutboundSchema, type Outbound } from '#lib/gen/werbot/v1/system_pb.js';
import { m } from '#lib/paraglide/messages.js';
import { confirmCommand, heldLines, liveOutbound } from './held.svelte.js';

const now = new Date('2026-12-27T10:00:00Z');
const until = timestampFromDate(new Date('2026-12-27T17:40:00Z'));
const outbound = (init: MessageInitShape<typeof OutboundSchema>) => create(OutboundSchema, init);

beforeEach(() => vi.useFakeTimers({ now }));
afterEach(() => vi.useRealTimers());

test('a server that acts, and one of an older version, has no banner', () => {
	expect(heldLines(undefined, now)).toEqual([]);
	expect(heldLines(outbound({ stopped: false, installation: { address: 'werbot.example.test' } }), now)).toEqual([]);
});

test('everybody sees that the server waits, and nothing about gateways that the server does not send', () => {
	expect(heldLines(outbound({ stopped: true }), now)).toEqual([m.banner_held()]);
});

test('owners and admins see what revoked access means and how long the gateways can come back', () => {
	expect(heldLines(outbound({ stopped: true, gateways: { until, expired: 1n } }), now)).toEqual([
		m.banner_held(),
		m.banner_held_revoked(),
		`${m.gateways_held_until({ time: '7h 40m' })} ${m.gateways_held_lost()}`
	]);
	const line = (gateways: MessageInitShape<typeof OutboundSchema>['gateways'], at = now) => heldLines(outbound({ stopped: true, gateways }), at)[2];
	expect(line({ expired: 1n })).toBe(m.gateways_held_ended());
	expect(line({ until }, new Date('2026-12-27T17:40:00Z')), 'the time came while the page was open').toBe(m.gateways_held_ended());
	expect(line({ until, hostChanged: true }), 'the time says nothing then').toBe(m.gateways_held_host());
});

test('the command has the email as one word of the shell', () => {
	expect(confirmCommand('ada@example.test')).toBe('werbot-server installation confirm --by ada@example.test');
	expect(confirmCommand("o'neil$(x)@example.test")).toBe(`werbot-server installation confirm --by 'o'\\''neil$(x)@example.test'`);
});

// the banner of a layout with the features `loaded`
async function mounted(loaded: Outbound | (() => Outbound), ask: () => Promise<Outbound | undefined>, over: () => void, run: (stopped: () => boolean) => Promise<void>) {
	let live!: ReturnType<typeof liveOutbound>;
	const cleanup = $effect.root(() => {
		live = liveOutbound(typeof loaded === 'function' ? loaded : () => loaded, ask, over);
	});
	flushSync();
	await run(() => live.current?.stopped ?? false).finally(cleanup);
}
const pass = async (ms: number) => {
	await vi.advanceTimersByTimeAsync(ms);
	flushSync();
};

test('while the server is stopped it is asked once a minute, and the app loads anew once it acts', async () => {
	const ask = vi.fn().mockResolvedValueOnce(outbound({ stopped: true })).mockRejectedValueOnce(new Error('restarts')).mockResolvedValue(outbound({}));
	const over = vi.fn();
	await mounted(outbound({ stopped: true }), ask, over, async (stopped) => {
		await pass(59_999);
		expect(ask).not.toHaveBeenCalled();
		await pass(1);
		await pass(60_000);
		expect(ask).toHaveBeenCalledTimes(2);
		expect(stopped(), 'no answer changes nothing').toBe(true);
		expect(over).not.toHaveBeenCalled();
		await pass(60_000);
		expect(stopped()).toBe(false);
		expect(over).toHaveBeenCalledOnce();
		await pass(600_000);
		expect(ask).toHaveBeenCalledTimes(3);
	});
});

test('a server that acts is not asked', async () => {
	const ask = vi.fn();
	await mounted(outbound({}), ask, vi.fn(), async () => {
		await pass(600_000);
		expect(ask).not.toHaveBeenCalled();
	});
});

test('an answer that comes after the layout has loaded anew is dropped', async () => {
	let loaded = outbound({ stopped: true });
	let reply!: (o: Outbound) => void;
	const over = vi.fn();
	await mounted(() => loaded, () => new Promise((resolve) => (reply = resolve)), over, async (stopped) => {
		await pass(60_000);
		loaded = outbound({ stopped: true });
		reply(outbound({}));
		await pass(0);
		expect(stopped()).toBe(true);
		expect(over).not.toHaveBeenCalled();
	});
});
