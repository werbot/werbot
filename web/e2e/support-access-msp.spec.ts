import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { PAGE_SIZE } from '../src/lib/pager';
import { rpc } from './support/rpc';
import { shot } from './support/screens';
import { banner, customer, fitsWidth, mspRequest, newOrg, openCustomer, REASON, row, setParent, supportPerson, toast, type Person } from './support/support-access';

test.beforeEach(() => test.setTimeout(180_000)); // the first call compiles the fixture that writes to the database
test.afterEach(async ({ browser }) => {
	for (const context of browser.contexts()) await context.close();
});

const DESKTOP = { width: 1440, height: 900 };
const PHONE = { width: 390, height: 844 };

const screen = (page: Page, name: string) => shot(page, `sdd/stage50-msp/screens/core/${name}.png`);
const organizationOf = async (p: Person): Promise<{ id: string; name: string }> => (await rpc(p.page, 'werbot.v1.AuthService/GetSession', {})).organization;
const card = (page: Page) => page.getByRole('group', { name: en.support_access_msp_setting });
const mspAccess = async (page: Page) => (await rpc(page, 'werbot.v1.SettingsService/GetSettings', {})).settings.mspAccess;

const approvalWindow = (page: Page) => page.getByRole('dialog', { name: en.support_access_msp_window_title });

/** The open window shows all of its text without a scroll, on a phone and on a desktop. */
async function windowFits(page: Page, name: string) {
	for (const [size, suffix] of [[PHONE, '-390'], [DESKTOP, '']] as const) {
		await page.setViewportSize(size);
		const [has, needs] = await approvalWindow(page).locator('.miso-modal__content').evaluate((el) => [el.clientHeight, el.scrollHeight]);
		expect.soft(needs, name + suffix).toBe(has);
		await screen(page, name + suffix);
	}
}

/** The person asks for access to child as an admin of its parent. */
async function askAsMSP(tech: Person, child: string, reason: string) {
	await rpc(tech.page, 'werbot.v1.SupportAccessService/RequestAccess', { orgId: child, role: 'ROLE_ADMIN', duration: '3600s', reason });
	mspRequest(child);
}

test('the owner of a child organization opens it to the MSP, approves an entry and revokes it', async ({ browser }) => {
	const b = await newOrg(browser);
	const tech = await supportPerson(browser, { name: 'Ann Lee' });
	const [child, parent] = [await organizationOf(b.owner), await organizationOf(tech)];
	const { page } = b.owner;
	await page.setViewportSize(DESKTOP);

	await test.step('the setting stands only in an organization with a parent', async () => {
		await customer(b.owner);
		await expect(page.getByRole('group', { name: en.support_access_emergency_setting })).toBeVisible();
		await expect(card(page)).toHaveCount(0);
		setParent(child.id, parent.id);
		await page.reload();
		await expect(card(page)).toBeVisible();
		for (const text of [en.support_access_msp_intro, en.support_access_msp_scope, en.support_access_msp_trace, en.support_access_msp_daily]) {
			await expect(page.getByText(text, { exact: true })).toBeVisible();
		}
	});

	await test.step('the owner turns standing on and off', async () => {
		for (const [label, value] of [[en.support_access_msp_standing, 'standing'], [en.support_access_msp_approval, 'approval']]) {
			await card(page).getByText(label, { exact: true }).click();
			await page.getByRole('button', { name: en.settings_save, exact: true }).click();
			await expect.poll(() => mspAccess(page)).toBe(value);
			await page.reload();
			await expect(card(page).locator(`input[value="${value}"]`)).toBeChecked();
			await screen(page, `setting-${value}`);
		}
		await page.setViewportSize(PHONE);
		await screen(page, 'setting-390');
		await page.setViewportSize(DESKTOP);
	});

	await test.step('the request names the MSP, and the window says what its admin gets', async () => {
		await askAsMSP(tech, child.id, REASON);
		await page.reload();
		await expect(row(page, tech.name).getByText(`${en.support_access_msp}: ${parent.name}`)).toBeVisible();
		await fitsWidth(page, en.support_access_approve, en.support_access_deny);
		await screen(page, 'request');
		await row(page, tech.name).getByRole('button', { name: en.support_access_approve }).click();
		const w = approvalWindow(page);
		await expect(w.getByText(parent.name, { exact: true })).toBeVisible();
		for (const text of [
			en.support_access_msp_settings_note,
			en.support_access_msp_can,
			en.support_access_msp_not_see,
			en.support_access_msp_cannot,
			en.support_access_msp_daily,
			en.support_access_msp_denial_note
		]) {
			await expect(w.getByText(text, { exact: true })).toBeVisible();
		}
		await windowFits(page, 'window');
		await w.getByRole('button', { name: en.support_access_approve }).click();
		await toast(page, en.support_access_msp_approved);
	});

	await test.step('the banner and the members name the MSP', async () => {
		await page.goto('/people/members');
		await expect(banner(page)).toContainText(`MSP access by ${tech.name} (${tech.login}) of ${parent.name} is active until`);
		await expect(row(page, tech.name).getByText(/^MSP until/)).toBeVisible();
		await screen(page, 'banner');
		await openCustomer(tech, child.name);
	});

	await test.step('the owner revokes: with standing on, the question says that the next entry needs an approval', async () => {
		await rpc(page, 'werbot.v1.SettingsService/UpdateSettings', { settings: { mspAccess: 'standing' }, updateMask: 'mspAccess' });
		await customer(b.owner, 'active');
		await row(page, tech.name).getByRole('button', { name: en.support_access_revoke }).click();
		const question = page.getByRole('dialog', { name: en.support_access_msp_revoke_title });
		await expect(question.getByText(en.support_access_msp_revoke_standing)).toBeVisible();
		await screen(page, 'revoke');
		await question.getByRole('button', { name: en.support_access_revoke }).click();
		await toast(page, en.support_access_msp_revoked);
		await banner(tech.page).getByRole('button', { name: en.support_access_end }).click();
		await expect(tech.page).toHaveURL(/\/login/);
		await toast(tech.page, en.support_access_msp_signed_out);
	});

	await test.step('the journal names the MSP beside the events of its access', async () => {
		await page.goto('/activity/audit?action=support_access');
		await expect(row(page, 'support_access.revoke').getByText(`${en.support_access_msp}: ${parent.name}`)).toBeVisible();
		await screen(page, 'journal');
	});
});

test('a parent is not deleted before its children, and the list of the installation shows who has one', async ({ browser }) => {
	const b = await newOrg(browser);
	const tech = await supportPerson(browser);
	const [child, parent] = [await organizationOf(b.owner), await organizationOf(tech)];
	setParent(child.id, parent.id);
	const { page } = tech;
	await page.setViewportSize(DESKTOP);

	await test.step('the refusal of the deletion says what to do', async () => {
		await page.goto('/settings/organization');
		await page.locator('.ph__toolbar').getByRole('button', { name: en.orgdata_delete, exact: true }).click();
		const dialog = page.getByRole('dialog', { name: en.orgdata_delete });
		await dialog.getByLabel(en.org_create_name, { exact: true }).fill(parent.name);
		await dialog.getByRole('button', { name: en.orgdata_delete, exact: true }).click();
		await toast(page, en.error_org_has_children);
		await expect(dialog).toBeVisible();
		await screen(page, 'delete-parent');
	});

	await test.step('the column Parent', async () => {
		// the list is paged, oldest first: the parent may stand on an earlier page than its child, and then its id is shown
		let at = 1;
		let shown: { id: string }[] = [];
		for (; ; at++) {
			({ organizations: shown } = await rpc(page, 'werbot.v1.InstanceService/ListOrganizations', { page: at, pageSize: PAGE_SIZE }));
			expect(shown.length, 'the child is in the list').toBeGreaterThan(0);
			if (shown.some((o) => o.id === child.id)) break;
		}
		await page.goto(`/instance/organizations?page=${at}`);
		await expect(page.getByRole('columnheader', { name: en.instance_orgs_parent })).toBeVisible();
		const expected = shown.some((o) => o.id === parent.id) ? parent.name : parent.id;
		await expect(row(page, child.id).getByRole('cell').nth(5)).toHaveText(expected);
		await row(page, child.id).scrollIntoViewIfNeeded();
		await screen(page, 'organizations');
	});
});

test('the longest names of an MSP leave the window without a scroll and the pages as wide as they are', async ({ browser }) => {
	const b = await newOrg(browser);
	const wide = '\uff37'.repeat(128);
	// one login of this length: support-access-fit.spec.ts has the other
	const tech = await supportPerson(browser, { org: wide, name: wide, login: 'v'.repeat(32) });
	const [child, parent] = [await organizationOf(b.owner), await organizationOf(tech)];
	setParent(child.id, parent.id);
	await askAsMSP(tech, child.id, '\uff37\n'.repeat(500));
	const { page } = b.owner;
	await page.setViewportSize(DESKTOP);
	await customer(b.owner);
	await fitsWidth(page, en.support_access_approve, en.support_access_deny);
	await page.getByRole('button', { name: en.support_access_approve }).click();
	await windowFits(page, 'window-longest');
	await approvalWindow(page).getByRole('button', { name: en.support_access_approve }).click();
	await toast(page, en.support_access_msp_approved);
	for (const size of [DESKTOP, PHONE]) {
		await page.setViewportSize(size);
		await page.goto('/');
		await expect(banner(page)).toBeVisible();
		const [has, needs] = await page.locator('main').evaluate((el) => [el.clientWidth, el.scrollWidth]);
		expect.soft(needs, `main at ${size.width}`).toBe(has);
	}
});
