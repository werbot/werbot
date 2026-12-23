import { Code, ConnectError, type CallOptions } from '@connectrpc/connect';
import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { toasts } from '#lib/ui/index.js';
import { OrgExportSchema, type OrgExport } from '#lib/gen/werbot/v1/organization_pb.js';
import { ExportList } from './exportList.svelte.js';

const client = vi.hoisted(() => ({ listExports: vi.fn(), startExport: vi.fn(), getExport: vi.fn() }));
const people = vi.hoisted(() => ({ listMembers: vi.fn() }));
const stepUp = vi.hoisted(() => vi.fn());
vi.mock('#lib/api.js', () => ({ orgExports: client, members: people }));
vi.mock('#lib/stepup.svelte.js', () => ({ requestStepUp: stepUp }));

const NOW = new Date('2026-12-22T12:00:00Z');
const HOUR = 3_600_000;
const make = (x: MessageInitShape<typeof OrgExportSchema> = {}, hoursAgo = 0) =>
	create(OrgExportSchema, { id: 'x1', status: 'ready', bytes: 2048n, createdAt: timestampFromDate(new Date(NOW.getTime() - hoursAgo * HOUR)), requestedBy: 'u1', downloadUrl: '/api/exports/x1', ...x });
const answers = (...exports: OrgExport[]) => client.listExports.mockResolvedValue({ exports });
const down = () => new ConnectError('down', Code.Unavailable);
const later = (ms: number) => vi.advanceTimersByTimeAsync(ms);
const told = () => toasts.map((t) => `${t.tone}: ${t.text}`);

async function opened(...exports: OrgExport[]) {
	answers(...exports);
	const model = new ExportList();
	const leave = model.open();
	await later(0);
	client.listExports.mockClear();
	return { model, leave };
}

beforeEach(() => {
	vi.useFakeTimers({ now: NOW });
	vi.resetAllMocks();
	toasts.length = 0;
	client.startExport.mockResolvedValue({});
	people.listMembers.mockResolvedValue({ members: [{ user: { id: 'u1', login: 'ann' } }] });
});
afterEach(() => (vi.useRealTimers(), vi.unstubAllGlobals()));

test('the list refreshes while an export runs and stops at its end', async () => {
	const { model } = await opened(make({ status: 'pending' }));
	await later(10_000);
	expect(client.listExports).toHaveBeenCalledTimes(1);
	answers(make({ status: 'running' }));
	await later(20_000);
	expect(client.listExports).toHaveBeenCalledTimes(3);
	answers(make());
	await later(10_000);
	expect(model.list[0].status).toBe('ready');
	client.listExports.mockClear();
	await later(HOUR);
	expect(client.listExports).not.toHaveBeenCalled();
});

test('the refresh waits for a slow answer', async () => {
	await opened(make({ status: 'running' }));
	client.listExports.mockReturnValue(new Promise(() => {}));
	await later(HOUR);
	expect(client.listExports).toHaveBeenCalledTimes(1);
});

test('the refresh stops when the page is left, also during a request', async () => {
	const { leave } = await opened(make({ status: 'running' }));
	leave();
	await later(HOUR);
	expect(client.listExports).not.toHaveBeenCalled();

	const second = await opened(make({ status: 'running' }));
	let reply = (_: unknown) => {};
	client.listExports.mockReturnValue(new Promise((r) => (reply = r)));
	await later(10_000);
	second.leave();
	reply({ exports: [make({ status: 'running' })] });
	await later(HOUR);
	expect(client.listExports).toHaveBeenCalledTimes(1);
});

test('a start that ends after the page was left begins no refresh', async () => {
	const { model, leave } = await opened();
	client.startExport.mockImplementation(async () => (leave(), answers(make({ status: 'pending' })), {}));
	await model.start();
	client.listExports.mockClear();
	await later(HOUR);
	expect(client.listExports).not.toHaveBeenCalled();
});

test('a failed refresh keeps the list, says nothing and is made again', async () => {
	const { model } = await opened(make({ status: 'running' }));
	client.listExports.mockRejectedValue(down());
	await later(20_000);
	expect(client.listExports).toHaveBeenCalledTimes(2);
	expect(model).toMatchObject({ failed: false, loaded: true });
	expect(model.list).toHaveLength(1);
	expect(toasts).toHaveLength(0);
});

test('a failed load is a toast until a reload succeeds', async () => {
	client.listExports.mockRejectedValue(down());
	const model = new ExportList();
	model.open();
	await later(0);
	expect(model.failed).toBe(true);
	expect(toasts).toHaveLength(1);
	answers();
	await model.load();
	expect(model).toMatchObject({ failed: false, loaded: true });
});

test('the answer to an older question is dropped', async () => {
	const { model } = await opened();
	let old = (_: unknown) => {};
	client.listExports.mockReturnValueOnce(new Promise((r) => (old = r)));
	const first = model.load();
	answers(make({ status: 'pending' }));
	await model.start();
	old({ exports: [] });
	await first;
	expect(model.list.map((x) => x.status)).toEqual(['pending']);
});

test('the start is open again once a day has passed', async () => {
	const { model } = await opened(make({}, 23));
	expect(model.next).toBeDefined();
	await later(HOUR - 1000);
	expect(client.listExports).not.toHaveBeenCalled();
	await later(2000);
	expect(client.listExports).toHaveBeenCalledTimes(1);
	expect(model.next).toBeUndefined();
	client.listExports.mockClear();
	await later(48 * HOUR);
	expect(client.listExports).not.toHaveBeenCalled();
});

test('the day is over by the clock of the server, not by that of the browser', async () => {
	// by the server it is NOW; the browser is 3 hours behind, then 3 hours ahead
	for (const [hours, created, closed] of [[-3, 25, false], [-3, 23, true], [3, 25, false], [3, 23, true]] as const) {
		vi.setSystemTime(NOW.getTime() + hours * HOUR);
		client.listExports.mockImplementation(async (_: unknown, options: CallOptions) => {
			options.onHeader?.(new Headers({ date: new Date(Date.now() - hours * HOUR).toUTCString() }));
			return { exports: [make({}, created)] };
		});
		const model = new ExportList();
		const leave = model.open();
		await later(0);
		expect(!!model.next, `${hours} ${created}`).toBe(closed);
		// it opens when an hour has passed there
		await later(HOUR + 2000);
		expect(model.next, `${hours} ${created}`).toBeUndefined();
		leave();
	}
});

test('without the time of the server the clock of the browser counts', async () => {
	client.listExports.mockImplementation(async (_: unknown, options: CallOptions) => (options.onHeader?.(new Headers()), { exports: [make({}, 25)] }));
	const model = new ExportList();
	await model.load();
	expect(model.next).toBeUndefined();
	client.listExports.mockResolvedValue({ exports: [make({}, 23)] });
	await model.load();
	expect(model.next).toBeDefined();
});

test('without the time of the server a clock far behind makes no loop of requests', async () => {
	await opened(make({}, -24 * 60));
	await later(23 * HOUR);
	expect(client.listExports).not.toHaveBeenCalled();
});

test('the dialog opens only on a fresh list, which has the export that another owner made since', async () => {
	const { model } = await opened();
	let reply = (_: unknown) => {};
	client.listExports.mockReturnValue(new Promise((r) => (reply = r)));
	const done = model.askStart();
	await later(5000);
	expect(model).toMatchObject({ busy: true, asking: false });
	reply({ exports: [make({}, 30)] });
	await done;
	expect(model).toMatchObject({ busy: false, asking: true });
	expect(model.list.map((x) => x.status)).toEqual(['ready']);
	expect(toasts).toHaveLength(0);
});

test('no dialog when the fresh list closes the start or does not come', async () => {
	for (const [now, says] of [[make({ status: 'running' }, 30), /^neutral: An export is not finished yet/], [make({}, 2), /^neutral: One export a day is possible, the next one at/]] as const) {
		const { model } = await opened();
		toasts.length = 0;
		answers(now);
		await model.askStart();
		expect(model).toMatchObject({ busy: false, asking: false });
		expect(told()).toEqual([expect.stringMatching(says)]);
		expect(`neutral: ${model.closed}`).toMatch(says);
	}
	const { model } = await opened();
	toasts.length = 0;
	client.listExports.mockRejectedValue(down());
	await model.askStart();
	expect(model).toMatchObject({ busy: false, asking: false, failed: true });
	expect(told()).toEqual([expect.stringMatching(/^alert: /)]);
});

test('a start closes the dialog and shows the new export', async () => {
	const { model } = await opened();
	model.asking = true;
	client.startExport.mockImplementation(async () => (expect(model).toMatchObject({ asking: false, busy: true }), answers(make({ status: 'pending' })), {}));
	await model.start();
	expect(model.list[0].status).toBe('pending');
	expect(model.busy).toBe(false);
	expect(told()).toEqual([expect.stringMatching(/^success: Export started\./)]);
});

test('a refused second start tells why and is no error', async () => {
	const { model } = await opened();
	const refusals = [
		{ error: new ConnectError('next export possible at 2026-12-23T10:00:00Z: too many requests', Code.ResourceExhausted), now: make({}, 2), says: /^neutral: One export a day is possible, the next one at .*2026/ },
		{ error: new ConnectError('an export of the organization is not finished yet: failed precondition', Code.FailedPrecondition), now: make({ status: 'running' }, 30), says: /^neutral: An export is not finished yet/ }
	];
	for (const { error, now, says } of refusals) {
		toasts.length = 0;
		client.startExport.mockRejectedValue(error);
		answers(now);
		await model.start();
		expect(told()).toEqual([expect.stringMatching(says)]);
		// the new list closes the button for the same reason
		expect(`neutral: ${model.closed}`).toMatch(says);
	}
	toasts.length = 0;
	client.startExport.mockRejectedValue(down());
	await model.start();
	expect(told()[0]).toMatch(/^alert: /);
	expect(model.busy).toBe(false);
});

test('no second start while an export waits or runs, however old, and a failed one stops none', async () => {
	const closed = async (...list: OrgExport[]) => (await opened(...list)).model.closed;
	for (const status of ['pending', 'running']) for (const hours of [1, 30]) expect(await closed(make({ status }, hours)), `${status} ${hours}`).toMatch(/^An export is not finished yet/);
	expect(await closed(make({ status: 'failed' }, 1), make({ status: 'running' }, 2))).toMatch(/^An export is not finished yet/);
	expect(await closed(make({}, 1))).toMatch(/^One export a day/);
	expect(await closed(make({ status: 'failed' }, 1))).toBe('');
	expect(await closed(make({}, 30))).toBe('');
});

// what the server answers to each HEAD of the link, and the downloads the browser began
function downloads(...answers: number[]) {
	const asked = vi.fn(async (_url: string, _init: RequestInit) => ({ ok: answers[0] === 200, status: answers.shift() }));
	const begun: { href: string; download?: string }[] = [];
	vi.stubGlobal('fetch', asked);
	vi.stubGlobal('document', { createElement: () => { const a = { href: '', click: () => void begun.push(a) }; return a; } });
	client.getExport.mockResolvedValue({ export: make() });
	return { asked, begun };
}

test('a download with a fresh factor starts the link and asks nothing', async () => {
	const { model } = await opened(make());
	const { asked, begun } = downloads(200);
	await model.download('x1');
	expect(client.getExport).toHaveBeenCalledWith({ id: 'x1' });
	expect(asked).toHaveBeenCalledExactlyOnceWith('/api/exports/x1', expect.objectContaining({ method: 'HEAD' }));
	expect(stepUp).not.toHaveBeenCalled();
	expect(begun).toEqual([expect.objectContaining({ href: '/api/exports/x1', download: '' })]);
	expect(model.busy).toBe(false);
});

test('a download with an old factor asks for one, and the file comes only after it', async () => {
	const { model } = await opened(make());
	const { begun } = downloads(403, 200);
	let confirm = (_: boolean) => {};
	stepUp.mockReturnValue(new Promise((r) => (confirm = r)));
	const done = model.download('x1');
	await later(0);
	expect(stepUp).toHaveBeenCalledOnce();
	expect(begun).toHaveLength(0);
	// a second click while the dialog is open begins nothing
	await model.download('x1');
	expect(client.getExport).toHaveBeenCalledOnce();
	confirm(true);
	await done;
	expect(begun).toHaveLength(1);
	expect(toasts).toHaveLength(0);
});

test('a download that is cancelled or refused starts no link', async () => {
	const { model } = await opened(make());
	let run = downloads(403);
	stepUp.mockResolvedValue(false);
	await model.download('x1');
	expect(run.begun).toHaveLength(0);
	expect(toasts).toHaveLength(0);

	stepUp.mockResolvedValue(true);
	const say = { 401: 'alert: Invalid credentials or the session has expired', 403: 'alert: You do not', 404: 'alert: This export can no longer', 409: 'alert: The action is not possible', 503: 'alert: The server is unavailable' };
	for (const codes of [[401], [403, 403], [404], [403, 404], [409], [503], [403, 503]]) {
		const last = codes.at(-1) as keyof typeof say;
		toasts.length = 0;
		stepUp.mockClear();
		client.listExports.mockClear();
		run = downloads(...codes);
		const asks = codes[0] === 403 ? 1 : 0;
		await model.download('x1');
		expect(run.begun, String(last)).toHaveLength(0);
		expect(told(), String(last)).toEqual([expect.stringContaining(say[last])]);
		expect(stepUp, String(last)).toHaveBeenCalledTimes(asks);
		// the row of an export that is gone does not stay, and a state that refuses the file is read again
		expect(client.listExports, String(last)).toHaveBeenCalledTimes(last === 404 || last === 409 ? 1 : 0);
		expect(model.busy).toBe(false);
	}
});

test('a person who has yet to set up a required factor is refused before the link is asked', async () => {
	const { model } = await opened(make());
	const { asked, begun } = downloads(403);
	client.getExport.mockRejectedValue(new ConnectError('mfa enrollment required', Code.PermissionDenied));
	await model.download('x1');
	expect(told()).toEqual([expect.stringMatching(/^alert: /)]);
	expect(asked).not.toHaveBeenCalled();
	expect(stepUp).not.toHaveBeenCalled();
	expect(begun).toHaveLength(0);
	expect(model.busy).toBe(false);
});

test('a download of an export that has expired meanwhile shows the new list', async () => {
	const { model } = await opened(make());
	const { asked, begun } = downloads(200);
	client.getExport.mockResolvedValue({ export: make({ status: 'expired', downloadUrl: '' }) });
	answers(make({ status: 'expired', downloadUrl: '' }));
	await model.download('x1');
	expect(asked).not.toHaveBeenCalled();
	expect(begun).toHaveLength(0);
	expect(told()).toEqual(['alert: This export can no longer be downloaded.']);
	expect(model.list[0].status).toBe('expired');
});
