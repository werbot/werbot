import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { rpc } from './support/rpc';
import { choose } from './support/select';
import { approvalWindow, approve, banner, customer, fitsWidth, grantAdmin, myRequests, newOrg, openCustomer, supportPerson } from './support/support-access';

test.afterEach(async ({ browser }) => {
	for (const context of browser.contexts()) await context.close();
});

// the longest texts that a request can have: the window shows all of it, with the button, without a scroll
test('the longest texts leave the approval window without a scroll and the list with its buttons', async ({ browser }) => {
	test.setTimeout(240_000); // compiles the fixture that grants the right
	const b = await newOrg(browser);
	// a login takes no full width, and there is one of it in the installation
	const long = await supportPerson(browser, { name: '\uff37'.repeat(128), login: 'w'.repeat(32) });
	const plain = await supportPerson(browser);
	const owner = b.owner;
	const orgId = (await rpc(owner.page, 'werbot.v1.AuthService/GetSession', {})).organization.id;
	const ticket = '\uff37'.repeat(256);
	const short = 'Routine check of the backups.';
	// 5 requests of one person to an organization an hour: the first person makes all of them
	const cases = [
		{ what: 'the name alone', who: long, ticket: '', reason: short },
		{ what: 'the ticket alone', who: plain, ticket, reason: short },
		{ what: 'all, full width', who: long, ticket, reason: '\uff37'.repeat(1000) },
		{ what: 'all, many lines', who: long, ticket, reason: '\uff37\n'.repeat(500) },
		{ what: 'all, an empty run', who: long, ticket, reason: short + '\n'.repeat(950) + 'last line' },
		{ what: 'all, one word', who: long, ticket, reason: 'x'.repeat(1000) }
	];
	for (const { what, who, ...asked } of cases) {
		const { request } = await rpc(who.page, 'werbot.v1.SupportAccessService/RequestAccess', { orgId, role: 'ROLE_ADMIN', duration: '3600s', ...asked });
		for (const size of [
			{ width: 1440, height: 900 },
			{ width: 390, height: 844 }
		]) {
			await owner.page.setViewportSize(size);
			await customer(owner);
			// the name in the list is cut, not the list made wider; a phone scrolls every list sideways
			if (size.width === 1440) await fitsWidth(owner.page, en.support_access_approve, en.support_access_deny);
			await owner.page.getByRole('button', { name: en.support_access_approve }).click();
			const w = approvalWindow(owner.page);
			await expect(w.getByText(en.support_access_denial_note)).toBeInViewport({ ratio: 1 });
			await expect(w.getByRole('button', { name: en.support_access_approve })).toBeInViewport({ ratio: 1 });
			await expect(w.getByText(who.login, { exact: true })).toBeInViewport({ ratio: 1 });
			const [has, needs] = await w.locator('.miso-modal__content').evaluate((el) => [el.clientHeight, el.scrollHeight]);
			expect.soft(needs, `${what} at ${size.width}`).toBe(has);
		}
		await rpc(who.page, 'werbot.v1.SupportAccessService/EndAccess', { id: request.id });
	}

	// the list of the person of support names the organization, which its owners chose
	const wide = await newOrg(browser, 'Customer', { org: '\uff37'.repeat(128) });
	const wideId = (await rpc(wide.owner.page, 'werbot.v1.AuthService/GetSession', {})).organization.id;
	// a sentence that fills the column of the reason, and a ticket under it
	const sentence = 'The nightly deploy to the payment service failed twice with a timeout, and the gateway logged nothing.';
	await rpc(plain.page, 'werbot.v1.SupportAccessService/RequestAccess', { orgId: wideId, role: 'ROLE_ADMIN', duration: '3600s', ticket: 'SUP-4821', reason: sentence });
	await approve(wide.owner, plain.name);
	await plain.page.setViewportSize({ width: 1440, height: 900 });
	await myRequests(plain, 'active');
	await fitsWidth(plain.page, en.support_access_open_org, en.support_access_end);

	// the list and the form name the organization by its id too, and the emergency warning is in view. Another one of the
	// same name is asked for: the one that the person has access to now is not offered
	const twin = await newOrg(browser, 'Customer', { org: wide.name });
	const twinId = (await rpc(twin.owner.page, 'werbot.v1.AuthService/GetSession', {})).organization.id;
	await expect(plain.page.getByRole('row').getByText(wideId, { exact: true })).toBeInViewport({ ratio: 1 });
	const form = plain.page.getByRole('dialog', { name: en.support_access_request_title });
	for (const size of [
		{ width: 1280, height: 720 },
		{ width: 390, height: 844 }
	]) {
		await plain.page.setViewportSize(size);
		await myRequests(plain);
		await plain.page.getByRole('button', { name: en.support_access_request, exact: true }).click();
		await choose(form.getByLabel(en.support_access_organization), wide.name);
		await expect(form.getByText(en.support_access_org_id.replace('{id}', twinId))).toBeInViewport({ ratio: 1 });
		await form.getByText(en.support_access_emergency, { exact: true }).click();
		await expect(form.getByText(en.support_access_emergency_hint)).toBeInViewport({ ratio: 1 });
		await expect(form.getByRole('button', { name: en.support_access_start_emergency })).toBeInViewport({ ratio: 1 });
	}
});

// a name without a space: the banner wraps it, and no page gets wider than its place
test('a long name without spaces does not widen the pages of the banner', async ({ browser }) => {
	test.setTimeout(180_000);
	const b = await newOrg(browser);
	const solid = await supportPerson(browser, { name: 'W'.repeat(128) });
	const orgId = (await rpc(b.owner.page, 'werbot.v1.AuthService/GetSession', {})).organization.id;
	await rpc(solid.page, 'werbot.v1.SupportAccessService/RequestAccess', { orgId, role: 'ROLE_MEMBER', duration: '900s', reason: 'Routine check of the backups.' });
	await approve(b.owner, solid.name);
	await openCustomer(solid, b.name);
	// the banner of the own access, with its button, and the banner that the owner reads
	for (const page of [solid.page, b.owner.page]) {
		for (const size of [
			{ width: 1440, height: 900 },
			{ width: 390, height: 844 }
		]) {
			await page.setViewportSize(size);
			await page.goto('/');
			await expect(banner(page)).toBeVisible();
			const [has, needs] = await page.locator('main').evaluate((el) => [el.clientWidth, el.scrollWidth]);
			expect.soft(needs, `main at ${size.width}`).toBe(has);
		}
	}

	// the instance admins: two people of one name without a space, told apart by their logins, each with its button in view
	const twin = await newOrg(browser, 'Support', { name: solid.name });
	grantAdmin(twin.owner.email);
	const admin = await (await browser.newContext()).newPage();
	await loginAsOwner(admin);
	const rows = admin.getByRole('listitem').filter({ hasText: solid.name });
	for (const size of [
		{ width: 1440, height: 900 },
		{ width: 390, height: 844 }
	]) {
		await admin.setViewportSize(size);
		await admin.goto('/instance/users');
		await expect(rows).toHaveCount(2);
		for (const login of [solid.login, twin.owner.login]) {
			const row = rows.filter({ hasText: login });
			await row.getByRole('button', { name: en.instance_admins_remove }).scrollIntoViewIfNeeded();
			await expect(row.getByRole('button', { name: en.instance_admins_remove })).toBeInViewport({ ratio: 1 });
			await expect(row.getByText(login)).toBeInViewport({ ratio: 1 });
		}
		const [has, needs] = await admin.locator('main').evaluate((el) => [el.clientWidth, el.scrollWidth]);
		expect.soft(needs, `admins at ${size.width}`).toBe(has);
		await rows.first().getByRole('button', { name: en.instance_admins_remove }).click();
		const w = admin.getByRole('dialog', { name: en.instance_admins_remove });
		// which of the two it is about
		await expect(w.getByText(solid.login, { exact: true }).or(w.getByText(twin.owner.login, { exact: true }))).toBeInViewport({ ratio: 1 });
		await expect(w.getByRole('button', { name: en.instance_admins_remove })).toBeInViewport({ ratio: 1 });
		await expect(w.getByText(en.instance_admins_confirm)).toBeInViewport({ ratio: 1 });
		await w.getByRole('button', { name: en.common_cancel }).click();
	}
});
