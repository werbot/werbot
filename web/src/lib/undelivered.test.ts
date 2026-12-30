import { create, toBinary } from '@bufbuild/protobuf';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { access, accessRequests } from '#lib/api.js';
import { RevokeGrantResponseSchema } from '#lib/gen/werbot/v1/access_request_pb.js';
import { m } from '#lib/paraglide/messages.js';
import { toast, toasts } from '#lib/ui/toaster.svelte.js';

const app = vi.hoisted(() => ({ page: { data: {} as Record<string, unknown> }, invalidate: vi.fn() }));
vi.mock('$app/state', () => ({ page: app.page }));
vi.mock('$app/navigation', () => ({ invalidate: app.invalidate }));

// the answers of the server, for the transport that every client uses, those of werbot-ee too
const fetched = vi.fn<typeof fetch>();
const answer = (headers: Record<string, string>) =>
	fetched.mockImplementation(async () => new Response(toBinary(RevokeGrantResponseSchema, create(RevokeGrantResponseSchema)) as BodyInit, { headers: { 'Content-Type': 'application/proto', ...headers } }));
const shown = () => toasts.map((t) => [t.tone, t.text, t.count]);
const warning = ['warning', m.toast_undelivered(), 1];
const saved = () => toast({ tone: 'success', text: 'Grant revoked' });

beforeEach(() => {
	vi.useFakeTimers();
	app.page.data = {};
	app.invalidate.mockClear();
	vi.stubGlobal('fetch', fetched);
});
afterEach(() => {
	vi.runAllTimers();
	vi.useRealTimers();
	vi.unstubAllGlobals();
	expect(toasts).toEqual([]);
});

test('a warning stands in the place of the message of success', async () => {
	answer({ 'Werbot-Not-Delivered': 'gateways' });
	await accessRequests.revokeGrant({ id: 'x' });
	await vi.advanceTimersByTimeAsync(2000); // the page loads its list first
	saved();
	expect(shown()).toEqual([warning]);
	saved();
	expect(shown(), 'the next one is about something else').toEqual([warning, ['success', 'Grant revoked', 1]]);
});

test('a page without a message shows the warning alone, and takes no later message', async () => {
	answer({ 'Werbot-Not-Delivered': 'gateways' });
	await access.deleteBinding({ id: 'x' });
	expect(shown()).toEqual([warning]);
	vi.runAllTimers();
	saved();
	expect(shown()).toEqual([['success', 'Grant revoked', 1]]);
});

test('an error after the warning still shows', async () => {
	answer({ 'Werbot-Not-Delivered': 'gateways' });
	await access.deleteBinding({ id: 'x' });
	toast({ tone: 'alert', text: 'The list could not be loaded' });
	expect(shown()).toEqual([warning, ['alert', 'The list could not be loaded', 1]]);
});

test('an answer without the header changes no message', async () => {
	answer({});
	await accessRequests.revokeGrant({ id: 'x' });
	saved();
	expect(shown()).toEqual([['success', 'Grant revoked', 1]]);
});

test('a page from before the stop asks for the banner, one that shows it does not', async () => {
	answer({});
	await access.deleteBinding({ id: 'x' });
	expect(app.invalidate).not.toHaveBeenCalled();
	answer({ 'Werbot-Not-Delivered': 'gateways' });
	await access.deleteBinding({ id: 'x' });
	expect(app.invalidate).toHaveBeenCalledExactlyOnceWith('app:features');
	app.page.data = { features: { outbound: { stopped: true } } };
	await access.deleteBinding({ id: 'x' });
	expect(app.invalidate).toHaveBeenCalledOnce();
});
