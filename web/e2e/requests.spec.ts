import { create, fromBinary, toBinary } from '@bufbuild/protobuf';
import { expect, test, type Locator, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { GetRequestRequestSchema, GetRequestResponseSchema } from '../src/lib/gen/werbot/v1/access_request_pb';
import { ListAccessibleResourcesResponseSchema } from '../src/lib/gen/werbot/v1/resource_pb';
import { GetFeaturesResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import { choose } from './support/select';
import { BOB, loginAsOwner, loginWithNext } from './support/auth';
import { rpc } from './support/rpc';
import { shot } from './support/screens';

test('member requests access, owner approves, lock is created and removed', async ({ page, browser, baseURL }) => {
	test.setTimeout(90_000);
	await loginAsOwner(page);
	// its own resource: e2e-target belongs to sessions.spec, which runs later
	// the embedded gateway registers its "local" pool shortly after the server starts
	const pool = async () =>
		((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(pool, { timeout: 30_000 }).toBeTruthy();
	const local = await pool();
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: 'e2e-jit',
		type: 'ssh',
		gatewayId: local.id,
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
	});

	try {
		// owner: a manual policy "prod" on e2e-jit that every user may request, approved by owners and admins
		await page.goto('/policies/approvals');
		await page.getByRole('button', { name: en.approvals_new }).click();
		const policy = page.getByRole('dialog', { name: en.approvals_new });
		await policy.getByLabel(en.approvals_name).fill('prod');
		await choose(policy.getByLabel(en.approvals_add_resource), 'e2e-jit');
		await policy.getByText(en.approvals_all_users).click();
		await policy.getByRole('button', { name: en.approvals_create }).click();
		await expect(policy).toHaveCount(0);
		await expect(page.getByRole('button', { name: 'prod', exact: true })).toBeVisible();
		await expect(page.getByRole('row').filter({ hasText: 'prod' })).toContainText(en.approvals_rule_core);

		// bob (accepted in identity.spec) asks for 2h in his own browser context
		const bobContext = await browser.newContext({ baseURL });
		const bob = await bobContext.newPage();
		await bob.goto('/login');
		await loginWithNext(bob, BOB);
		await expect(bob).toHaveURL('/');
		await bob.goto('/requests');
		await bob.getByRole('button', { name: en.requests_new }).click();
		const form = bob.getByRole('dialog', { name: en.requests_new });
		await choose(form.getByLabel(en.requests_resource), 'e2e-jit');
		await form.getByLabel(en.requests_duration).fill('2h');
		await form.getByLabel(en.requests_reason).fill('deploy');
		// a malformed ticket key is refused with the server's reason; the form stays open
		await form.getByLabel(en.requests_ticket).fill('OPS 12');
		await form.getByRole('button', { name: en.requests_submit }).click();
		await expect(bob.getByText('invalid ticket key')).toBeVisible();
		await expect(form).toBeVisible();
		// the form trims the ticket key
		await form.getByLabel(en.requests_ticket).fill(' OPS-12 ');
		await bob.waitForFunction(() => document.getAnimations().length === 0);
		await shot(bob, 'sdd/stage32-itsm/screens/t3-new-request.png');
		await form.getByRole('button', { name: en.requests_submit }).click();
		await expect(bob).toHaveURL(/\/requests\?id=/);
		const bobDrawer = bob.getByRole('dialog', { name: 'e2e-jit' });
		await expect(bobDrawer.getByText(en.requests_status_pending)).toBeVisible();

		// owner: the "To approve" tab counts it; approve from the drawer
		await page.goto('/requests');
		const toApprove = page.getByRole('tab', { name: new RegExp(en.requests_tab_to_approve) });
		await expect(toApprove).toContainText('1');
		await toApprove.click();
		await page.getByRole('button', { name: 'e2e-jit' }).click();
		const drawer = page.getByRole('dialog', { name: 'e2e-jit' });
		await expect(ticketRow(drawer)).toContainText('OPS-12');
		await page.waitForFunction(() => document.getAnimations().length === 0);
		await shot(page, 'sdd/stage32-itsm/screens/t3-request-drawer.png');
		await drawer.getByRole('button', { name: en.requests_approve }).click();
		await expect(page.getByText(en.requests_approved)).toBeVisible();
		await expect(drawer.getByText(en.requests_status_approved)).toBeVisible();
		// the owner's vote is the only one: voter, step 1, approve, ui
		const vote = drawer.getByRole('table').getByRole('row').filter({ hasText: en.requests_vote_approve });
		await expect(vote).toHaveCount(1);
		for (const cell of ['owner', '1', en.requests_vote_approve, 'ui']) await expect(vote.getByRole('cell', { name: cell, exact: true })).toBeVisible();
		// a decided request offers no decision
		await expect(drawer.getByRole('button', { name: en.requests_approve })).toHaveCount(0);
		await expect(drawer.getByRole('button', { name: en.requests_deny })).toHaveCount(0);
		await expect(toApprove).toContainText('0');

		// bob: the request is approved and the grant is active
		await bob.reload();
		await expect(bobDrawer.getByText(en.requests_status_approved)).toBeVisible();
		await bobDrawer.getByRole('button', { name: 'Close' }).click();
		await expect(bobDrawer).toHaveCount(0);
		await expect(bob).toHaveURL(/\/requests$/);
		await bob.getByRole('tab', { name: new RegExp(en.requests_grants_title) }).click();
		await expect(bob.getByRole('table').getByText('e2e-jit')).toBeVisible();
		await bobContext.close();

		// owner: lock bob, then delete the lock
		await page.goto('/locks');
		await page.getByRole('button', { name: en.locks_new }).click();
		const lock = page.getByRole('dialog', { name: en.locks_new });
		await choose(lock.getByLabel(en.locks_target, { exact: true }), `${BOB.name} (${BOB.login})`);
		await lock.getByLabel(en.locks_reason).fill('incident');
		await lock.getByRole('button', { name: en.locks_new }).click();
		const row = page.getByRole('row').filter({ hasText: 'incident' });
		await expect(row).toContainText(`${BOB.name} (${BOB.login})`);
		await row.getByRole('button', { name: en.common_more }).click();
		await page.getByRole('menuitem', { name: en.locks_delete }).click();
		await page.getByRole('dialog', { name: en.locks_delete }).getByRole('button', { name: en.locks_delete }).click();
		await expect(page.getByText(en.locks_empty)).toBeVisible();

		// owner: strict lock mode persists
		await page.goto('/settings');
		await page.getByText(en.settings_lock_mode_strict, { exact: true }).click();
		await page.getByRole('button', { name: en.settings_save }).click();
		await expect(page.getByText(en.settings_saved)).toBeVisible();
		await page.reload();
		await expect(page.getByRole('radio', { name: en.settings_lock_mode_strict })).toBeChecked();
	} finally {
		// later specs share the database: best_effort again, no policy, no resource (its grant goes with it)
		await rpc(page, 'werbot.v1.SettingsService/UpdateSettings', { settings: { lockMode: 'best_effort' }, updateMask: 'lockMode' });
		const { approvalPolicies } = await rpc(page, 'werbot.v1.ApprovalPolicyService/ListApprovalPolicies', {});
		for (const p of approvalPolicies ?? []) await rpc(page, 'werbot.v1.ApprovalPolicyService/DeleteApprovalPolicy', { id: p.id });
		await rpc(page, 'werbot.v1.ResourceService/DeleteResource', { id: resource.id });
	}
});

// the drawer row of a request's ticket key
const ticketRow = (drawer: Locator) => drawer.locator('.miso-property').filter({ has: drawer.page().getByText(en.requests_ticket_label, { exact: true }) });

test('request drawer shows the ticket row only for a request with a ticket', async ({ page }) => {
	await loginAsOwner(page);
	// GetRequest answers two requests: one with a ServiceNow ticket, one without
	const tickets: Record<string, string> = { '019a0000-0000-7000-8000-000000000001': 'CHG0030001', '019a0000-0000-7000-8000-000000000002': '' };
	await page.route('**/werbot.v1.AccessRequestService/GetRequest', (r) => {
		const { id } = fromBinary(GetRequestRequestSchema, r.request().postDataBuffer()!);
		const request = { id, kind: 'access', status: 'pending', resourceName: `e2e-ticket-${tickets[id] || 'none'}`, requesterLogin: 'bob', ticket: tickets[id] };
		r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(GetRequestResponseSchema, create(GetRequestResponseSchema, { request }))) });
	});
	const [withTicket, without] = Object.keys(tickets);

	await page.goto(`/requests?id=${withTicket}`);
	const drawer = page.getByRole('dialog', { name: 'e2e-ticket-CHG0030001' });
	await expect(ticketRow(drawer)).toContainText('CHG0030001');

	await page.goto(`/requests?id=${without}`);
	const plain = page.getByRole('dialog', { name: 'e2e-ticket-none' });
	// positive control: the drawer shows the request before the row is checked
	await expect(plain.getByText(en.requests_status_pending)).toBeVisible();
	await expect(ticketRow(plain)).toHaveCount(0);
});

test('ticket refusals of the ticket system show the server text', async ({ page }) => {
	await loginAsOwner(page);
	// one requestable resource; CreateRequest answers as an edition with the itsm module would (Connect error JSON)
	const list = create(ListAccessibleResourcesResponseSchema, { resources: [{ id: '019a0000-0000-7000-8000-0000000000aa', name: 'e2e-itsm', requestable: true }] });
	await page.route('**/werbot.v1.ResourceService/ListAccessibleResources', (r) =>
		r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(ListAccessibleResourcesResponseSchema, list)) })
	);
	const answers = [
		{ status: 400, code: 'failed_precondition', message: 'ticket system jira is not configured' },
		{ status: 503, code: 'unavailable', message: 'ticket system unavailable' },
		{ status: 503, code: 'unavailable', message: 'upstream connect error' }
	];
	await page.route('**/werbot.v1.AccessRequestService/CreateRequest', (r) => {
		const { status, code, message } = answers.shift()!;
		return r.fulfill({ status, contentType: 'application/json', body: JSON.stringify({ code, message }) });
	});
	await page.goto('/requests');
	await page.getByRole('button', { name: en.requests_new }).click();
	const form = page.getByRole('dialog', { name: en.requests_new });
	await choose(form.getByLabel(en.requests_resource), 'e2e-itsm');
	const send = form.getByRole('button', { name: en.requests_submit });
	await send.click();
	await expect(page.getByText('ticket system jira is not configured')).toBeVisible();
	await send.click();
	await expect(page.getByText('ticket system unavailable')).toBeVisible();
	// any other refusal of the same code keeps the generic text
	await send.click();
	await expect(page.getByText(en.error_unavailable)).toBeVisible();
	await expect(page.getByText('upstream connect error')).toHaveCount(0);
	await expect(form).toBeVisible();
});

test('chat_approve hidden without chatops feature', async ({ page }) => {
	await loginAsOwner(page);
	await page.goto('/policies/approvals');
	await page.getByRole('button', { name: en.approvals_new }).click();
	const policy = page.getByRole('dialog', { name: en.approvals_new });
	// positive control: the form and its other flags are there
	await expect(policy.getByText(en.approvals_break_glass)).toBeVisible();
	await expect(policy.getByText(en.approvals_chat_approve)).toHaveCount(0);
});

// GetFeatures answers chatops, as an edition with the chatops module would
const withChatops = (page: Page) =>
	page.route('**/werbot.v1.SystemService/GetFeatures', (r) =>
		r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(GetFeaturesResponseSchema, create(GetFeaturesResponseSchema, { features: ['chatops'] }))) })
	);

test('chat_approve asks to confirm before it is enabled', async ({ page }) => {
	await loginAsOwner(page);
	await withChatops(page);
	const name = 'e2e-chat';
	await rpc(page, 'werbot.v1.ApprovalPolicyService/CreateApprovalPolicy', { name, mode: 'manual', resourceSelector: { labels: { env: name } }, requesters: { allUsers: true } });
	const saved = async () => ((await rpc(page, 'werbot.v1.ApprovalPolicyService/ListApprovalPolicies', {})).approvalPolicies ?? []).find((p: { name: string }) => p.name === name);
	// proto JSON leaves a false bool out
	const stored = async () => (await saved())?.chatApprove ?? false;
	try {
		await page.goto('/policies/approvals');
		await page.getByRole('button', { name, exact: true }).click();
		const drawer = page.getByRole('dialog', { name });
		const box = drawer.getByRole('checkbox', { name: en.approvals_chat_approve });
		const label = drawer.getByText(en.approvals_chat_approve, { exact: true });
		const confirm = page.getByRole('dialog', { name: en.approvals_chat_approve_confirm_title });
		await expect(box).not.toBeChecked();

		// cancel and Escape leave it off and the drawer open
		await label.click();
		await expect(confirm.getByText(en.approvals_chat_approve_confirm_body)).toBeVisible();
		await expect(box).not.toBeChecked();
		await confirm.getByRole('button', { name: en.common_cancel }).click();
		await expect(confirm).toHaveCount(0);
		await expect(box).not.toBeChecked();
		await label.click();
		await expect(confirm).toBeVisible();
		await page.keyboard.press('Escape');
		await expect(confirm).toHaveCount(0);
		await expect(drawer).toBeVisible();
		await expect(box).not.toBeChecked();

		// confirmed: on and saved
		await label.click();
		await confirm.getByRole('button', { name: en.approvals_chat_approve_confirm_ok }).click();
		await expect(box).toBeChecked();
		await drawer.getByRole('button', { name: en.settings_save }).click();
		await expect(drawer).toHaveCount(0);
		await expect.poll(stored).toBe(true);

		// turning it off needs no confirmation
		await page.getByRole('button', { name, exact: true }).click();
		await expect(box).toBeChecked();
		await label.click();
		await expect(confirm).toHaveCount(0);
		await expect(box).not.toBeChecked();
		await drawer.getByRole('button', { name: en.settings_save }).click();
		await expect(drawer).toHaveCount(0);
		await expect.poll(stored).toBe(false);
	} finally {
		const p = await saved();
		if (p) await rpc(page, 'werbot.v1.ApprovalPolicyService/DeleteApprovalPolicy', { id: p.id });
	}
});
