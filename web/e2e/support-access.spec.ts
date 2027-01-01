import { fromBinary, toBinary } from '@bufbuild/protobuf';
import { expect, test, type Page } from '@playwright/test';
import { ListRequestsResponseSchema, GetRequestResponseSchema } from '../src/lib/gen/werbot/v1/access_request_pb';
import { GetRunResponseSchema } from '../src/lib/gen/werbot/v1/agent_pb';
import { ListSessionsRequestSchema, SessionServiceGetSessionResponseSchema } from '../src/lib/gen/werbot/v1/session_pb';
import en from '../messages/en.json' with { type: 'json' };
import { answer, rpc } from './support/rpc';
import { choose } from './support/select';
import {
	approvalWindow,
	approve,
	ask,
	banner,
	customer,
	decide,
	invite,
	mailingReplica,
	myRequests,
	newOrg,
	openCustomer,
	ranCommands,
	REASON,
	row,
	sent,
	signInAgain,
	statusOfNewest,
	supportPerson,
	toast
} from './support/support-access';

test.beforeEach(() => test.setTimeout(180_000)); // the first test compiles the fixture that grants the right
test.afterEach(async ({ browser }) => {
	for (const context of browser.contexts()) await context.close();
});

const revoked = (page: Page) => page.getByRole('dialog', { name: en.support_access_revoke_title });

test('an owner approves in the window that says what support gets, and revokes while support is at work', async ({ browser }) => {
	const b = await newOrg(browser);
	const sam = await supportPerson(browser);
	const owner = b.owner;

	await test.step('the request', async () => {
		await myRequests(sam);
		await ask(sam.page, b.name, { admin: true });
		await sent(sam.page);
		await expect(row(sam.page, b.name).getByText(en.support_access_status_pending, { exact: true })).toBeVisible();
		await ask(sam.page, b.name);
		await toast(sam.page, en.error_support_open_request);
		// five emoji are ten units of the browser and five characters of the server: the field says so, nothing is sent
		const form = sam.page.getByRole('dialog', { name: en.support_access_request_title });
		await form.getByLabel(en.requests_reason, { exact: true }).fill('\u{1F525}'.repeat(5));
		await form.getByRole('button', { name: en.support_access_request_submit }).click();
		await expect(form.getByText(en.support_access_reason_short)).toBeVisible();
		await expect(sam.page.getByText(/validation error/)).toHaveCount(0);
	});

	await test.step('the buttons of the row open the window and ask for nothing', async () => {
		const calls: string[] = [];
		owner.page.on('request', (r) => /SupportAccessService\/(Approve|Deny)/.test(r.url()) && calls.push(r.url()));
		await customer(owner);
		for (const button of [en.support_access_approve, en.support_access_deny]) {
			await row(owner.page, sam.name).getByRole('button', { name: button }).click();
			const w = approvalWindow(owner.page);
			for (const text of [en.support_access_settings_note, en.support_access_can, en.support_access_not_see, en.support_access_cannot, en.support_access_denial_note]) {
				await expect(w.getByText(text, { exact: true })).toBeVisible();
			}
			// the reason is the requester's text, never markup
			await expect(w.getByText(REASON, { exact: true })).toBeVisible();
			await expect(w.locator('.support-window b')).toHaveCount(0);
			await w.getByRole('button', { name: 'Close' }).click();
			await expect(w).toHaveCount(0);
		}
		expect(calls).toEqual([]);
		expect(await statusOfNewest(owner.page)).toBe('pending');
	});

	await test.step('approval', async () => {
		await approve(owner, sam.name);
		expect(await statusOfNewest(owner.page)).toBe('active');
		await owner.page.goto('/');
		await expect(banner(owner.page)).toBeVisible();
		await expect(banner(owner.page).getByRole('button')).toHaveCount(0);
		await owner.page.goto('/people/members');
		await expect(owner.page.getByText(/Support until/)).toBeVisible();
	});

	await test.step('support works in the organization, without the console of the installation', async () => {
		await openCustomer(sam, b.name);
		await expect(sam.page.getByRole('link', { name: en.instance_title, exact: true })).toHaveCount(0);
		await sam.page.goto('/instance/support-access');
		await expect(sam.page).toHaveURL('/');
		await sam.page.goto('/people/members');
		await expect(row(sam.page, owner.name).first()).toBeVisible();
	});

	await test.step('the owner revokes; the open page of support ends at the sign-in', async () => {
		await customer(owner, 'active');
		await row(owner.page, sam.name).getByRole('button', { name: en.support_access_revoke }).click();
		await revoked(owner.page).getByRole('button', { name: en.support_access_revoke }).click();
		await toast(owner.page, en.support_access_revoked);
		// the session is gone, so the answer is 401: that says nothing about the access, and the person is told to look
		await banner(sam.page).getByRole('button', { name: en.support_access_end }).click();
		await expect(sam.page).toHaveURL(/\/login/);
		await toast(sam.page, en.support_access_signed_out);
		await signInAgain(sam);
		await myRequests(sam, 'history');
		await expect(row(sam.page, b.name).getByText(en.support_access_status_revoked, { exact: true })).toBeVisible();
		await customer(owner, 'history');
		await expect(row(owner.page, sam.name).getByText(en.support_access_status_revoked, { exact: true })).toBeVisible();
	});
});

test('a denial, a withdrawal and an end from the console', async ({ browser }) => {
	const b = await newOrg(browser);
	const sam = await supportPerson(browser);
	const owner = b.owner;

	await myRequests(sam);
	await ask(sam.page, b.name);
	await sent(sam.page);
	await decide(owner, sam.name, en.support_access_deny, en.support_access_denied);
	expect(await statusOfNewest(owner.page)).toBe('denied');
	await myRequests(sam, 'history');
	await expect(row(sam.page, b.name).getByText(en.support_access_status_denied, { exact: true })).toBeVisible();

	await ask(sam.page, b.name);
	await sent(sam.page);
	await row(sam.page, b.name).getByRole('button', { name: en.support_access_withdraw }).click();
	await toast(sam.page, en.support_access_withdrawn);
	expect(await statusOfNewest(owner.page)).toBe('expired');

	await ask(sam.page, b.name);
	await sent(sam.page);
	await approve(owner, sam.name);
	await myRequests(sam, 'active');
	await row(sam.page, b.name).getByRole('button', { name: en.support_access_end }).click();
	await toast(sam.page, en.support_access_ended);
	expect(await statusOfNewest(owner.page)).toBe('ended');
	// the person stays signed in: the access was not this session
	await expect(sam.page).toHaveURL(/\/instance\/support-access/);

	await ask(sam.page, b.name);
	await sent(sam.page);
	await approve(owner, sam.name);
	await myRequests(sam, 'active');
	const listed = row(sam.page, b.name);
	await expect(listed.getByRole('button', { name: en.support_access_end })).toBeVisible();

	await test.step('the console whose session ended does not say that the access did', async () => {
		await rpc(sam.page, 'werbot.v1.AuthService/Logout', {});
		await listed.getByRole('button', { name: en.support_access_end }).click();
		await expect(sam.page).toHaveURL(/\/login/);
		await toast(sam.page, en.error_unauthenticated);
		await expect(sam.page.getByText(en.support_access_ended)).toHaveCount(0);
		expect(await statusOfNewest(owner.page)).toBe('active');
	});

	await test.step('an access that was revoked while the list showed it does not open', async () => {
		await signInAgain(sam);
		await myRequests(sam, 'active');
		await expect(listed).toBeVisible();
		await customer(owner, 'active');
		await row(owner.page, sam.name).getByRole('button', { name: en.support_access_revoke }).click();
		await revoked(owner.page).getByRole('button', { name: en.support_access_revoke }).click();
		await toast(owner.page, en.support_access_revoked);
		await listed.getByRole('button', { name: en.support_access_open_org }).click();
		// the organization is there: the words must not say that it is not
		await toast(sam.page, /you have no access to it/);
	});
});

test('an emergency access starts at once, the customer can turn it off, and the person ends it', async ({ browser }) => {
	const b = await newOrg(browser);
	const other = await newOrg(browser);
	const sam = await supportPerson(browser);
	const owner = b.owner;
	const setting = async (choice: string) => {
		await customer(owner);
		await owner.page.getByText(choice, { exact: true }).click();
		await owner.page.getByRole('button', { name: en.settings_save, exact: true }).click();
		await toast(owner.page, en.settings_saved);
	};
	const replica = await mailingReplica();
	try {
		await setting(en.support_access_emergency_disabled);
		await myRequests(sam, 'pending', replica.url);
		await ask(sam.page, b.name, { emergency: true });
		await toast(sam.page, en.error_support_emergency_disabled);

		await setting(en.support_access_emergency_allowed);
		await test.step('an emergency is never carried over', async () => {
			const form = sam.page.getByRole('dialog', { name: en.support_access_request_title });
			const box = form.getByRole('checkbox', { name: en.support_access_emergency });
			const tick = () => form.getByText(en.support_access_emergency, { exact: true }).click();
			const opened = async () => {
				await sam.page.getByRole('button', { name: en.support_access_request, exact: true }).click();
				await expect(box).not.toBeChecked();
				await expect(form.getByRole('button', { name: en.support_access_request_submit })).toBeVisible();
			};
			const cancel = async () => {
				await form.getByRole('button', { name: en.common_cancel }).click();
				await expect(form).toHaveCount(0);
			};
			// the form that was refused is still on the screen, ticked
			await expect(box).toBeChecked();
			await cancel();
			await opened();
			await tick();
			await cancel();
			await opened();
			await choose(form.getByLabel(en.support_access_organization), b.name);
			// the chosen organization is named by its id, whatever its name looks like
			const { organization } = await rpc(b.owner.page, 'werbot.v1.AuthService/GetSession', {});
			await expect(form.getByText(en.support_access_org_id.replace('{id}', organization.id))).toBeVisible();
			await tick();
			await choose(form.getByLabel(en.support_access_organization), other.name);
			await expect(box).not.toBeChecked();
			await cancel();
		});
		await ask(sam.page, b.name, { emergency: true });
		await sent(sam.page, en.support_access_started);
		await expect(sam.page).toHaveURL(/tab=active/);
		await expect(row(sam.page, b.name).getByText(en.support_access_emergency_mark, { exact: true })).toBeVisible();
		await owner.page.goto('/');
		await expect(banner(owner.page)).toBeVisible();

		await openCustomer(sam, b.name);
		await banner(sam.page).getByRole('button', { name: en.support_access_end }).click();
		await expect(sam.page).toHaveURL(/\/login/);
		await customer(owner, 'history');
		await expect(row(owner.page, sam.name).getByText(en.support_access_status_ended, { exact: true })).toBeVisible();
		await expect(row(owner.page, sam.name).getByText(en.support_access_emergency_mark, { exact: true })).toBeVisible();

		// once in 24 hours, and the refusal says from when, in the reader's zone
		await signInAgain(sam);
		await myRequests(sam, 'pending', replica.url);
		await ask(sam.page, b.name, { emergency: true });
		await toast(sam.page, new RegExp(en.error_support_emergency_used.replace('{time}', '.+\\d')));
	} finally {
		await replica.stop();
	}
});

test('support sees no command text, and an admin of the customer has no buttons', async ({ browser }) => {
	const b = await newOrg(browser);
	const sam = await supportPerson(browser);
	const owner = b.owner;
	const admin = await invite(browser, b, 'ROLE_ADMIN');
	const marker = `secret-${Date.now()}`;
	const refusal = await ranCommands(owner, 'e2e-hidden', marker);

	await myRequests(sam);
	await ask(sam.page, b.name, { admin: true });
	await sent(sam.page);

	await test.step('the page of the admin', async () => {
		await customer(admin);
		const pending = row(admin.page, sam.name);
		await expect(pending).toBeVisible();
		await expect(pending.getByRole('button', { name: en.support_access_approve })).toHaveCount(0);
		await expect(pending.getByRole('button', { name: en.support_access_deny })).toHaveCount(0);
		await expect(admin.page.getByRole('radio', { name: en.support_access_emergency_disabled })).toBeDisabled();
		await expect(admin.page.getByRole('button', { name: en.settings_save, exact: true })).toHaveCount(0);
		await pending.getByRole('button', { name: sam.name }).click();
		await expect(approvalWindow(admin.page)).toBeVisible();
		await expect(approvalWindow(admin.page).getByRole('button', { name: en.support_access_approve })).toHaveCount(0);
		await expect(approvalWindow(admin.page).getByRole('button', { name: en.support_access_deny })).toHaveCount(0);
	});

	await approve(owner, sam.name);
	await customer(admin, 'active');
	await expect(row(admin.page, sam.name).getByRole('button', { name: en.support_access_revoke })).toHaveCount(0);
	await owner.page.goto('/activity/sessions');
	await expect(row(owner.page, marker)).toBeVisible();

	await openCustomer(sam, b.name);
	const page = sam.page;
	const hidden = page.getByText(en.support_hidden_text);

	await test.step('the session list, the session and the audit event', async () => {
		await page.goto('/activity/sessions');
		await expect(row(page, 'e2e-hidden').getByText(en.support_hidden_text)).toBeVisible();
		await expect(page.getByText(marker)).toHaveCount(0);
		await page.getByRole('link', { name: 'e2e-hidden' }).first().click();
		await expect(page).toHaveURL(/\/activity\/sessions\/[0-9a-f-]{36}$/);
		await expect(hidden).toBeVisible();

		// a session with children needs a cluster: here it is this session as one of a web resource, and its children are
		// the sessions of the organization, as the server empties them for support
		await page.route('**/werbot.v1.SessionService/GetSession', async (route) => {
			const response = await route.fetch();
			const res = fromBinary(SessionServiceGetSessionResponseSchema, await response.body());
			res.session!.kind = 'http';
			await route.fulfill({ response, body: Buffer.from(toBinary(SessionServiceGetSessionResponseSchema, res)) });
		});
		await page.route('**/werbot.v1.SessionService/ListSessions', (route) => {
			const req = fromBinary(ListSessionsRequestSchema, route.request().postDataBuffer()!);
			if (!req.parentId) return route.continue();
			req.parentId = '';
			return route.continue({ postData: Buffer.from(toBinary(ListSessionsRequestSchema, req)) });
		});
		await page.reload();
		const children = page.locator('section').filter({ has: page.getByRole('heading', { name: en.sessions_children }) });
		await expect(children.getByRole('row').getByText(en.support_hidden_text).first()).toBeVisible();
		await expect(page.getByText(en.sessions_col_command, { exact: true }).first()).toBeVisible();
		expect(await hidden.count()).toBe(1 + (await children.getByText(en.support_hidden_text).count())); // the session itself says it too
		await expect(page.getByText(marker)).toHaveCount(0);
		await page.unrouteAll();

		await page.goto('/activity/audit?action=session');
		await page.getByRole('button', { name: refusal, exact: true }).first().click();
		const drawer = page.getByRole('dialog');
		await expect(drawer.getByText(en.support_hidden_text).first()).toBeVisible();
		await expect(drawer.getByText(marker)).toHaveCount(0);
	});

	// a request with a plan and an agent run need an agent: the answers of a server that hid their texts
	await test.step('a request with a plan', async () => {
		const request = {
			id: '019d0000-0000-7000-8000-000000000001',
			kind: 'plan',
			status: 'pending',
			resourceName: 'e2e-hidden',
			textHidden: true,
			steps: [{ resource: 'e2e-hidden', decision: 'approval' }]
		};
		await answer(page, '**/werbot.v1.AccessRequestService/ListRequests', ListRequestsResponseSchema, () => ({ requests: [request] }));
		await answer(page, '**/werbot.v1.AccessRequestService/GetRequest', GetRequestResponseSchema, () => ({ request }));
		await page.goto(`/activity/requests?id=${request.id}`);
		await expect(page.getByRole('dialog').getByRole('row').getByText(en.support_hidden_text)).toBeVisible();
	});

	await test.step('an agent run and its replay', async () => {
		const run = '019d0000-0000-7000-8000-000000000002';
		await answer(page, '**/werbot.v1.AgentService/GetRun', GetRunResponseSchema, () => ({
			run: { id: run, agentName: 'e2e-agent', status: 'ended' },
			textHidden: true,
			sessions: [{ id: '019d0000-0000-7000-8000-000000000003', resourceName: 'e2e-hidden' }]
		}));
		await page.goto(`/activity/agents/runs/${run}`);
		const title = page.getByRole('button', { name: `e2e-hidden · ${en.support_hidden_text}` });
		await title.click();
		await expect(page.getByRole('dialog').getByText(en.support_hidden_text)).toBeVisible();
	});
});
