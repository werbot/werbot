import { fromBinary } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { expect, test, type Page, type Request, type Route } from '@playwright/test';
import {
	ListSessionsRequestSchema,
	ListSessionsResponseSchema,
	SessionServiceGetSessionRequestSchema,
	SessionServiceGetSessionResponseSchema,
	TerminateSessionResponseSchema
} from '../src/lib/gen/werbot/v1/session_pb';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { answer } from './support/fake';
import { shot } from './support/screens';

// The calls are answered here: a test has no exec to record.
const PARENT = '019a0000-0000-7000-8000-00000000a000';
const CHILD = '019a0000-0000-7000-8000-00000000a001';
const OTHER = '019a0000-0000-7000-8000-00000000a002';
const TARGET = 'default/web/app';
const OTHER_TARGET = 'default/worker/app';
const LONG_COMMAND = `sh -c ${'x'.repeat(200)}`;

const at = timestampFromDate(new Date(Date.UTC(2026, 11, 22, 10)));
const ended = { resourceName: 'e2e-kube', startedAt: at, endedAt: at };
const parentSession = { id: PARENT, kind: 'http', ...ended };
const child = { id: CHILD, parentId: PARENT, kind: 'exec', target: TARGET, command: LONG_COMMAND, ...ended };
const other = { id: OTHER, parentId: PARENT, kind: 'terminal', target: OTHER_TARGET, command: 'sh', ...ended };

type Fake = typeof parentSession | typeof child;
type Answers = {
	/** replaces fields of the parent */
	parent?: object;
	/** the children on each page of the list */
	pages?: Fake[][];
	total?: number;
	/** replaces fields of both children */
	children?: object;
};

async function fakeSessions(page: Page, { parent = {}, pages = [[child, other]], total = pages.flat().length, children = {} }: Answers = {}) {
	const byId = new Map<string, object>([
		[PARENT, { ...parentSession, ...parent }],
		[CHILD, { ...child, ...children }],
		[OTHER, { ...other, ...children }]
	]);
	await page.route('**/werbot.v1.SessionService/GetSession', (r) => {
		const { id } = fromBinary(SessionServiceGetSessionRequestSchema, r.request().postDataBuffer()!);
		return answer(r, SessionServiceGetSessionResponseSchema, { session: byId.get(id) });
	});
	await page.route('**/werbot.v1.SessionService/ListSessions', (r) => {
		const req = fromBinary(ListSessionsRequestSchema, r.request().postDataBuffer()!);
		const rows = req.parentId === PARENT ? (pages[Math.max(req.page, 1) - 1] ?? []) : [];
		return answer(r, ListSessionsResponseSchema, { sessions: rows, total });
	});
}

// the paths of the session RPCs the page sends from now on
function sent(page: Page): string[] {
	const calls: string[] = [];
	page.on('request', (r) => {
		const [, method] = r.url().split('/werbot.v1.SessionService/');
		// the dashboard the login lands on may still be listing sessions; those lists name no parent
		if (!method || (method === 'ListSessions' && !fromBinary(ListSessionsRequestSchema, r.postDataBuffer()!).parentId)) return;
		calls.push(method);
	});
	return calls;
}

const childrenTitle = (page: Page) => page.getByRole('heading', { name: en.sessions_children });
const linkTo = (page: Page, id: string) => page.locator(`main a[href="/activity/sessions/${id}"]`);
const parentLink = (page: Page) => page.getByRole('link', { name: en.sessions_parent_open });

test('session page lists child sessions', async ({ page }) => {
	await loginAsOwner(page);
	await fakeSessions(page);
	await page.goto(`/activity/sessions/${PARENT}`);
	await expect(childrenTitle(page)).toBeVisible();
	await expect(page.getByRole('link', { name: TARGET, exact: true })).toHaveAttribute('href', `/activity/sessions/${CHILD}`);
	await expect(page.getByRole('link', { name: OTHER_TARGET, exact: true })).toHaveAttribute('href', `/activity/sessions/${OTHER}`);
	// the cell cuts a long command, the page of the child has all of it
	await expect(page.getByRole('cell', { name: `${LONG_COMMAND.slice(0, 80)}…` })).toBeVisible();
	await expect(page.getByText(LONG_COMMAND)).toHaveCount(0);
	// above the recording
	const title = await childrenTitle(page).boundingBox();
	const recording = await page.getByText(en.sessions_recording_none).boundingBox();
	expect(title!.y).toBeLessThan(recording!.y);
	await shot(page, 'screens/kubernetes/session-children.png');

	await linkTo(page, CHILD).click();
	await expect(parentLink(page)).toHaveAttribute('href', `/activity/sessions/${PARENT}`);
	await expect(page.getByText(LONG_COMMAND)).toBeVisible();
	await expect(childrenTitle(page)).toHaveCount(0);
	await shot(page, 'screens/kubernetes/session-child.png');
	await parentLink(page).click();
	await expect(childrenTitle(page)).toBeVisible();
	await expect(parentLink(page)).toHaveCount(0);
});

test('a page change of the child list shows its heading', async ({ page }) => {
	await loginAsOwner(page);
	const rows = (of: typeof child | typeof other) => Array.from({ length: 50 }, (_, i) => ({ ...of, id: `${of.id.slice(0, -4)}${of.kind === 'exec' ? 'b' : 'c'}${String(i).padStart(3, '0')}` }));
	await fakeSessions(page, { pages: [rows(child), rows(other)], total: 100 });
	await page.goto(`/activity/sessions/${PARENT}`);
	const second = page.getByRole('link', { name: '2', exact: true });
	await second.scrollIntoViewIfNeeded();
	await expect(childrenTitle(page)).not.toBeInViewport();
	await second.click();
	await expect(page.getByRole('link', { name: OTHER_TARGET, exact: true }).first()).toBeVisible();
	await expect(childrenTitle(page)).toBeInViewport();
});

test('leaving a later page of the list asks nothing more of the parent', async ({ page }) => {
	await loginAsOwner(page);
	await fakeSessions(page, { pages: [[child], [other]], total: 51 });
	await page.goto(`/activity/sessions/${PARENT}?page=2`);
	await expect(linkTo(page, OTHER)).toBeVisible();
	const calls = sent(page);
	await linkTo(page, OTHER).click();
	await expect(parentLink(page)).toBeVisible();
	await page.waitForTimeout(300); // nothing on the page tells that no request follows
	expect(calls).toEqual(['GetSession']);
});

test('a session without children shows no list', async ({ page }) => {
	await loginAsOwner(page);
	await fakeSessions(page, { pages: [[]] });
	await page.goto(`/activity/sessions/${PARENT}`);
	await expect(page.getByText(en.sessions_recording_none)).toBeVisible();
	await page.waitForLoadState('networkidle');
	await expect(childrenTitle(page)).toHaveCount(0);
	await expect(page.getByRole('table')).toHaveCount(0);
});

test('a terminal session asks for no children', async ({ page }) => {
	await loginAsOwner(page);
	await fakeSessions(page, { parent: { kind: 'terminal' } });
	const calls = sent(page);
	await page.goto(`/activity/sessions/${PARENT}`);
	await expect(page.getByText(en.sessions_recording_none)).toBeVisible();
	await page.waitForLoadState('networkidle');
	expect(calls).toEqual(['GetSession']);
	await expect(childrenTitle(page)).toHaveCount(0);
});

test('a failed list of child sessions can be retried', async ({ page }) => {
	await loginAsOwner(page);
	await fakeSessions(page);
	const list = '**/werbot.v1.SessionService/ListSessions';
	const fail = (r: Route) => r.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ code: 'internal', message: 'e2e' }) });
	// the later route answers first
	await page.route(list, fail);
	await page.goto(`/activity/sessions/${PARENT}`);
	await expect(page.getByText(en.common_load_failed)).toBeVisible();
	await page.unroute(list, fail);
	await page.getByRole('button', { name: en.common_retry }).click();
	await expect(childrenTitle(page)).toBeVisible();
});

test('the recording verdict of one session is not shown on another', async ({ page }) => {
	await loginAsOwner(page);
	await fakeSessions(page, { children: { recording: { chunks: 1, finished: true } } });
	let release = () => {};
	const held = new Promise<void>((resolve) => (release = resolve));
	// the recording of CHILD answers late and verified, the one of OTHER fails
	await page.route(`**/api/recordings/${CHILD}.cast`, async (r) => {
		await held;
		await r.fulfill({ headers: { 'X-Werbot-Recording-Verified': 'true' }, body: '{"version":2,"width":80,"height":24}\n' });
	});
	await page.route(`**/api/recordings/${OTHER}.cast`, (r) => r.fulfill({ status: 500 }));
	await page.goto(`/activity/sessions/${PARENT}`);
	const asked = page.waitForRequest(`**/api/recordings/${CHILD}.cast`);
	await linkTo(page, CHILD).click();
	await asked;
	await parentLink(page).click();
	await linkTo(page, OTHER).click();
	await expect(page.getByText(en.common_load_failed)).toBeVisible();

	const delivered = page.waitForResponse(`**/api/recordings/${CHILD}.cast`);
	release();
	await (await delivered).finished();
	await page.waitForTimeout(500); // nothing on the page tells that a dropped answer was handled
	await expect(page.getByText(en.sessions_recording_verified)).toHaveCount(0);
	// the control: the same answer marks its own session
	await parentLink(page).click();
	await linkTo(page, CHILD).click();
	await expect(page.getByText(en.sessions_recording_verified)).toBeVisible();
});

test('the late error of a session already left shows nowhere else', async ({ page }) => {
	await loginAsOwner(page);
	await fakeSessions(page);
	let release = () => {};
	const held = new Promise<void>((resolve) => (release = resolve));
	// the request of CHILD, not the one the parent sends for itself
	let sawChild = (_: Request) => {};
	const asked = new Promise<Request>((resolve) => (sawChild = resolve));
	// CHILD answers late and with an error; the others go on to fakeSessions
	await page.route('**/werbot.v1.SessionService/GetSession', async (r) => {
		if (fromBinary(SessionServiceGetSessionRequestSchema, r.request().postDataBuffer()!).id !== CHILD) return r.fallback();
		sawChild(r.request());
		await held;
		await r.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ code: 'not_found', message: 'e2e' }) });
	});
	await page.goto(`/activity/sessions/${PARENT}`);
	await linkTo(page, CHILD).click();
	const request = await asked;
	await page.goBack();
	await expect(childrenTitle(page)).toBeVisible();

	release();
	await (await request.response())!.finished();
	await page.waitForTimeout(500); // nothing on the page tells that a dropped answer was handled
	await expect(page.getByText(en.error_not_found)).toHaveCount(0);
	// the control: the same answer is told on its own page
	await linkTo(page, CHILD).click();
	await expect(page.getByText(en.error_not_found)).toBeVisible();
});

// the live parent, reached from a child
async function openParent(page: Page) {
	await loginAsOwner(page);
	await fakeSessions(page, { parent: { live: true, endedAt: undefined } });
	await page.route('**/werbot.v1.SessionService/TerminateSession', (r) => answer(r, TerminateSessionResponseSchema, {}));
	await page.goto(`/activity/sessions/${CHILD}`);
	await parentLink(page).click();
	await expect(childrenTitle(page)).toBeVisible();
	return {
		terminate: page.getByRole('button', { name: en.live_terminate, exact: true }),
		drawer: page.getByRole('dialog', { name: en.live_terminate_title })
	};
}

test('a cancelled terminate loads nothing, a confirmed one loads the session again', async ({ page }) => {
	const { terminate, drawer } = await openParent(page);
	const calls = sent(page);
	await terminate.click();
	await drawer.getByRole('button', { name: en.common_cancel }).click();
	await expect(drawer).toHaveCount(0);
	expect(calls).toEqual([]);

	await terminate.click();
	await drawer.getByLabel(en.live_terminate_reason).fill('e2e');
	await drawer.getByRole('button', { name: en.live_terminate_confirm }).click();
	await expect(drawer).toHaveCount(0);
	await expect.poll(() => calls.toSorted()).toEqual(['GetSession', 'ListSessions', 'TerminateSession']);
});

test('the terminate drawer does not follow to another session', async ({ page }) => {
	const { terminate, drawer } = await openParent(page);
	await terminate.click();
	await expect(drawer).toBeVisible();
	await page.goBack();
	await expect(parentLink(page)).toBeVisible();
	await expect(drawer).toHaveCount(0);
});
