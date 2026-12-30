import { Code, ConnectError } from '@connectrpc/connect';
import { beforeEach, expect, test, vi } from 'vitest';
import { m } from '#lib/paraglide/messages.js';
import { readLeftovers, removeLeftover, type Leftover } from './removal';

const calls = vi.hoisted(() => ({ toast: vi.fn(), recheck: vi.fn() }));
vi.mock('#lib/ui/index.js', () => ({ toast: calls.toast }));
vi.mock('./leftovers.svelte.js', () => ({ recheckLeftovers: calls.recheck }));

const row = (remove: () => Promise<unknown>, more: Partial<Leftover> = {}): Leftover => ({ name: 'x', confirm: 'y', remove, ...more });

beforeEach(() => vi.clearAllMocks());

test('an owner-only row has no removal for anyone else', async () => {
	const source = async () => [row(async () => 1, { ownerOnly: true }), row(async () => 1)];
	const removable = async (role: string) => (await readLeftovers(source, role)).map((r) => !!r.remove);
	expect(await removable('owner')).toEqual([true, true]);
	expect(await removable('admin')).toEqual([false, true]);
	expect(await removable('member')).toEqual([false, true]);
});

test('a removal runs, says so and asks about its page again', async () => {
	const remove = vi.fn().mockResolvedValue({ response: true });
	await removeLeftover(row(remove), '/settings/scim');
	expect(remove).toHaveBeenCalledOnce();
	expect(calls.toast).toHaveBeenCalledExactlyOnceWith({ tone: 'success', text: m.common_deleted() });
	expect(calls.recheck).toHaveBeenCalledExactlyOnceWith('/settings/scim');
	await removeLeftover(row(remove, { done: 'Released' }), '/settings/retention');
	expect(calls.toast).toHaveBeenLastCalledWith({ tone: 'success', text: 'Released' });
});

test('a string answer is a warning, not a success', async () => {
	await removeLeftover(row(async () => 'kept by the transmitter'), '/settings/ssf');
	expect(calls.toast).toHaveBeenCalledExactlyOnceWith({ tone: 'warning', text: 'kept by the transmitter' });
});

test('a refusal shows the reason of the server and still asks again', async () => {
	await removeLeftover(row(() => Promise.reject(new ConnectError('key store in use', Code.FailedPrecondition))), '/settings/key-stores');
	expect(calls.toast).toHaveBeenCalledExactlyOnceWith({ tone: 'alert', text: 'Key store in use' });
	expect(calls.recheck).toHaveBeenCalledExactlyOnceWith('/settings/key-stores');
});

test('a row without a removal does nothing', async () => {
	await removeLeftover({ name: 'x', confirm: 'y' }, '/settings/scim');
	expect(calls.toast).not.toHaveBeenCalled();
	expect(calls.recheck).not.toHaveBeenCalled();
});
