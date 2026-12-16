import { create, toBinary } from '@bufbuild/protobuf';
import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { GetFeaturesResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import { BOB, loginAsOwner, loginWithNext } from './support/auth';
import { rpc } from './support/rpc';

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

test('auto condition: an invalid one is refused, a valid one is saved and requests stay manual without a module', async ({ page, browser, baseURL }) => {
	test.setTimeout(60_000);
	await loginAsOwner(page);
	const name = 'e2e-cond';
	const pool = async () =>
		((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(pool, { timeout: 30_000 }).toBeTruthy();
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name,
		type: 'ssh',
		gatewayId: (await pool()).id,
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
	});
	await rpc(page, 'werbot.v1.ApprovalPolicyService/CreateApprovalPolicy', { name, mode: 'manual', resourceSelector: { resourceIds: [resource.id] }, requesters: { allUsers: true } });
	const saved = async () => ((await rpc(page, 'werbot.v1.ApprovalPolicyService/ListApprovalPolicies', {})).approvalPolicies ?? []).find((p: { name: string }) => p.name === name);
	try {
		await page.goto('/policies/approvals');
		await page.getByRole('button', { name, exact: true }).click();
		const drawer = page.getByRole('dialog', { name });
		const field = drawer.getByLabel(en.approvals_auto_condition);
		await expect(drawer.getByText(en.approvals_auto_condition_hint)).toBeVisible();

		// a misspelled attribute: the server's reason in a toast, the drawer stays open, nothing stored
		await field.fill('context.rsik < 30');
		await drawer.getByRole('button', { name: en.settings_save }).click();
		await expect(page.getByText(/invalid auto condition/)).toBeVisible();
		await expect(drawer).toBeVisible();
		expect((await saved())?.autoCondition).toBeUndefined();

		await field.fill('context.risk < 30');
		await drawer.getByRole('button', { name: en.settings_save }).click();
		await expect(drawer).toHaveCount(0);
		await expect.poll(async () => (await saved())?.autoCondition).toBe('context.risk < 30');
		await page.reload();
		await page.getByRole('button', { name, exact: true }).click();
		await expect(field).toHaveValue('context.risk < 30');

		// no module provides risk: the condition is false and bob's request waits for a vote
		const bobContext = await browser.newContext({ baseURL });
		const bob = await bobContext.newPage();
		await bob.goto('/login');
		await loginWithNext(bob, BOB);
		await expect(bob).toHaveURL('/');
		const { request } = await rpc(bob, 'werbot.v1.AccessRequestService/CreateRequest', { resourceId: resource.id, reason: 'deploy' });
		expect(request.status).toBe('pending');
		await bobContext.close();
	} finally {
		const p = await saved();
		if (p) await rpc(page, 'werbot.v1.ApprovalPolicyService/DeleteApprovalPolicy', { id: p.id });
		await rpc(page, 'werbot.v1.ResourceService/DeleteResource', { id: resource.id });
	}
});
