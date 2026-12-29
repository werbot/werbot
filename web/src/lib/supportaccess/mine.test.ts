import { Code, ConnectError } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import { render } from 'svelte/server';
import { beforeEach, expect, test, vi } from 'vitest';
import { toasts } from '#lib/ui/index.js';
import { SupportAccessRequestSchema } from '#lib/gen/werbot/v1/support_access_pb.js';
import { m } from '#lib/paraglide/messages.js';
import { endAccess, OwnEnd } from './end.svelte.js';
import { MyRequests, requestable } from './mine.svelte.js';
import SupportBanners from './SupportBanners.svelte';

const client = vi.hoisted(() => ({
	listRequests: vi.fn(),
	requestAccess: vi.fn(),
	endAccess: vi.fn(),
	listOrganizations: vi.fn(),
	listMyOrganizations: vi.fn()
}));
const nav = vi.hoisted(() => ({ goto: vi.fn(), invalidateAll: vi.fn() }));
const switching = vi.hoisted(() => ({ switchOrganization: vi.fn() }));
vi.mock('$app/state', () => ({ page: { data: {} } }));
vi.mock('$app/navigation', () => nav);
vi.mock('#lib/api.js', () => ({ supportAccess: client, instance: client, auth: client }));
vi.mock('#lib/orgs/switch.js', () => switching);

const request = (status: string) => create(SupportAccessRequestSchema, { id: 'r1', status, orgId: 'customer', orgName: 'Initech' });
const told = () => toasts.map((t) => t.text).join('\n');
const busy = new ConnectError('busy, try again later: unavailable', Code.Unavailable);
// the server ends the session with the access, before its answer is out
const gone = new ConnectError('unauthenticated', Code.Unauthenticated);

beforeEach(() => {
	vi.resetAllMocks();
	toasts.length = 0;
	client.listRequests.mockResolvedValue({ requests: [] });
});

test('the organizations of the form are those of every page that can be asked for', async () => {
	client.listMyOrganizations.mockResolvedValue({ organizations: [{ id: 'own' }] });
	const org = (id: string, state = 'active') => ({ id, name: `Org ${id}`, state });
	client.listOrganizations
		.mockResolvedValueOnce({ organizations: [org('own'), org('a')], nextPage: 2 })
		.mockResolvedValueOnce({ organizations: [org('b', 'suspended'), org('c', 'pending_deletion'), org('e', 'blocked')], nextPage: 0 });
	expect(await requestable()).toEqual([
		{ value: 'a', label: 'Org a' },
		{ value: 'b', label: 'Org b' }
	]);
	expect(client.listOrganizations).toHaveBeenLastCalledWith({ page: 2, pageSize: 200 });
});

test('the list of the page is the requests of the caller', async () => {
	await new MyRequests().load();
	expect(client.listRequests).toHaveBeenCalledWith({ mine: true });
});

test('a request shows what became of it; a refused one is a toast', async () => {
	const model = new MyRequests();
	client.requestAccess.mockResolvedValue({ request: request('active') });
	client.listRequests.mockResolvedValue({ requests: [request('active')] });
	expect((await model.send({ orgId: 'customer' }))?.status).toBe('active');
	expect(model.requests).toHaveLength(1);
	expect(told()).toBe(m.support_access_started());
	toasts.length = 0;
	client.requestAccess.mockRejectedValue(new ConnectError('support request already open: already exists', Code.AlreadyExists));
	expect(await model.send({ orgId: 'customer' })).toBeUndefined();
	expect(told()).toBe(m.error_support_open_request());
	expect(model.busy).toBe(false);
	// a refusal of the input has no words of its own: the server's are shown
	toasts.length = 0;
	client.requestAccess.mockRejectedValue(new ConnectError('ticket is too long', Code.InvalidArgument));
	await model.send({ orgId: 'customer' });
	expect(told()).toContain('ticket is too long');
});

test('a 401 is no answer about the access: only the status of the answer says that it ended', async () => {
	client.endAccess.mockResolvedValueOnce({ request: request('ended') });
	expect(await endAccess('r1')).toEqual({ status: 'ended' });
	client.endAccess.mockRejectedValueOnce(gone);
	expect(await endAccess('r1')).toBe('signedout');
	expect(told()).toBe('');
	client.endAccess.mockRejectedValueOnce(busy);
	expect(await endAccess('r1')).toBe('failed');
	expect(told()).toBe(m.error_busy());
});

test('the words of an end follow what the server did, and the list is read again', async () => {
	const model = new MyRequests();
	client.endAccess.mockResolvedValueOnce({ request: request('ended') });
	await model.end(request('active'));
	client.endAccess.mockResolvedValueOnce({ request: request('expired') });
	await model.end(request('pending'));
	expect(told()).toBe(`${m.support_access_ended()}\n${m.support_access_withdrawn()}`);
	// approved between the list and the press: an access was there, and it ended
	toasts.length = 0;
	client.endAccess.mockResolvedValueOnce({ request: request('ended') });
	await model.end(request('pending'));
	expect(told()).toBe(m.support_access_ended());
	expect(client.listRequests).toHaveBeenCalledTimes(3);
	expect(nav.goto).not.toHaveBeenCalled();
});

test('a 401 of the console is a failure: a toast and the sign-in, never done', async () => {
	const model = new MyRequests();
	client.endAccess.mockRejectedValueOnce(gone);
	await model.end(request('active'));
	expect(told()).toBe(m.error_unauthenticated());
	expect(toasts[0].tone).toBe('alert');
	expect(nav.goto.mock.calls).toEqual([['/login']]);
});

test('the organization of an active access opens; a refused switch reloads the list', async () => {
	const model = new MyRequests();
	const assign = vi.fn();
	vi.stubGlobal('location', { assign });
	switching.switchOrganization.mockResolvedValueOnce(true);
	await model.open(request('active'));
	expect(switching.switchOrganization).toHaveBeenCalledWith({ id: 'customer', name: 'Initech', ssoMethods: [] }, '/');
	expect(assign).toHaveBeenCalledWith('/');
	switching.switchOrganization.mockResolvedValueOnce(false);
	await model.open(request('active'));
	expect(assign).toHaveBeenCalledTimes(1);
	expect(client.listRequests).toHaveBeenCalledTimes(1);
	vi.unstubAllGlobals();
});

test('the button of the own banner is off while the call runs, works again after a failure, and leads to the sign-in', async () => {
	const button = new OwnEnd();
	let refuse!: (e: unknown) => void;
	client.endAccess.mockReturnValueOnce(new Promise((_, no) => (refuse = no)));
	const call = button.end('r1');
	expect(button.busy).toBe(true);
	refuse(busy);
	await call;
	expect(button.busy).toBe(false);
	expect(nav.goto).not.toHaveBeenCalled();
	client.endAccess.mockResolvedValueOnce({ request: request('ended') });
	await button.end('r1');
	expect(told()).toBe(m.error_busy());
	// the session is gone and nothing says that the access is: the person is told to look
	toasts.length = 0;
	client.endAccess.mockRejectedValueOnce(gone);
	await button.end('r1');
	expect(told()).toBe(m.support_access_signed_out());
	expect(nav.goto.mock.calls).toEqual([['/login'], ['/login']]);
	// an MSP admin has no console of the installation to look in
	toasts.length = 0;
	client.endAccess.mockRejectedValueOnce(gone);
	await button.end('r1', true);
	expect(told()).toBe(m.support_access_msp_signed_out());
});

const banners = [
	{ id: 'r1', text: 'Support access by Sam is active until 10:00.' },
	{ id: 'r2', text: 'Support access by Ann is active until 11:00.' }
];
const buttons = (own: string[]) => render(SupportBanners, { props: { list: banners, own } }).body.split(m.support_access_end()).length - 1;

test('the button that ends an access stands only in the banner of the own one', () => {
	const own = render(SupportBanners, { props: { list: banners, own: ['r2'] } }).body;
	expect(own.split(m.support_access_end())).toHaveLength(2);
	expect(own.indexOf(m.support_access_end())).toBeGreaterThan(own.indexOf('by Ann'));
	// the customer's people, and a session of support whose own list could not be read
	expect(buttons([])).toBe(0);
	expect(buttons(['another'])).toBe(0);
	expect(buttons(['r1', 'r2'])).toBe(2);
});
