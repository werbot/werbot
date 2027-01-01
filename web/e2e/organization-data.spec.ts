import { expect, test, type Page } from '@playwright/test';
import { GetFeaturesResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginWithNext, OWNER } from './support/auth';
import { fits } from './support/dialog';
import { answer, removeFactors, rpc } from './support/rpc';
import { shot } from './support/screens';
import { ed25519HostKey } from './support/sshkey';
import { addVirtualAuthenticator } from './support/webauthn';

// unique per run: the spec deletes and exports its own organization, and leaves the first one as it found it
// as long as a name may be, without a space: no dialog may scroll or widen with it
const SECOND = `Org-data-${Date.now()}-`.padEnd(128, 'W');
const ORG_PAGE = '/settings/organization';
const INSTANCE_PAGE = '/instance/organizations';
const PHONE = { width: 390, height: 844 };
const SMALL = { width: 375, height: 667 };
const DESKTOP = { width: 1280, height: 720 };

const screen = (page: Page, name: string) => shot(page, `sdd/stage47-org-data/screens/47d/${name}.png`);
const toast = (page: Page, text: string) => page.locator('.miso-toast').filter({ hasText: text });
const toolbar = (page: Page, name: string) => page.locator('.ph__toolbar').getByRole('button', { name, exact: true });
// of this organization: other specs name theirs after Acme too
const orgRow = (page: Page, name: string) => page.getByRole('row').filter({ has: page.getByText(name, { exact: true }) });
const banner = (page: Page) => page.locator('main .banners');

type Org = { id: string; name: string; state: string };
const organizations = async (page: Page) => (await rpc<{ organizations: Org[] }>(page, 'werbot.v1.InstanceService/ListOrganizations', { pageSize: 200 })).organizations;
const openOrg = async (page: Page, name: string) => {
	const { organizations: mine } = await rpc<{ organizations: Org[] }>(page, 'werbot.v1.AuthService/ListMyOrganizations', {});
	await rpc(page, 'werbot.v1.AuthService/SwitchOrganization', { orgId: mine.find((o) => o.name === name)!.id });
};

// a screenshot at the size of the project and one at each of two phones, the dialog fitting; fitsSmall: on the second too
async function dialogScreens(page: Page, title: string, name: string, fitsSmall = true) {
	await fits(page, title);
	await screen(page, name);
	for (const [suffix, size] of [['390', PHONE], ['375', SMALL]] as const) {
		await page.setViewportSize(size);
		if (size !== SMALL || fitsSmall) await fits(page, title, size);
		await screen(page, `${name}-${suffix}`);
	}
	await page.setViewportSize(DESKTOP);
}

// wide: a table of the app's lists that a phone scrolls sideways
async function pageScreens(page: Page, name: string, wide = false) {
	await screen(page, name);
	await page.setViewportSize(PHONE);
	if (!wide) expect(await page.locator('main').evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
	await screen(page, `${name}-390`);
	await page.setViewportSize(DESKTOP);
}

// the password, then the passkey that the spec has added
async function signIn(page: Page) {
	await page.context().clearCookies();
	await page.goto('/login');
	await loginWithNext(page);
	await page.getByRole('button', { name: en.auth_mfa_passkey }).click();
	await expect(page).toHaveURL('/');
}

// a state-changing action of the instance console: the row's menu, the question, the answer
async function act(page: Page, org: string, action: string, done: string, state: string, shots?: string) {
	await orgRow(page, org).getByRole('button', { name: en.common_more }).click();
	await page.getByRole('menuitem', { name: action, exact: true }).click();
	const dialog = page.getByRole('dialog', { name: action });
	if (shots) await dialogScreens(page, action, shots);
	await dialog.getByRole('button', { name: action, exact: true }).click();
	await expect(toast(page, done)).toBeVisible();
	await expect(page.locator('.miso-modal-overlay')).toHaveCount(0);
	await expect(orgRow(page, org).getByText(state, { exact: true })).toBeVisible();
}

test.describe('life cycle', () => {
	let enrolled = false;

	// a hook, and no finally: it runs also when the test ends by its timeout. A suspended first organization or a passkey
	// that stays would stop every later spec
	test.afterEach(async ({ page }) => {
		if (!enrolled) return;
		await signIn(page);
		const all = await organizations(page);
		const first = all.find((o) => o.name === OWNER.org)!;
		if (first.state !== 'active') await rpc(page, 'werbot.v1.InstanceService/ResumeOrganization', { orgId: first.id });
		await openOrg(page, OWNER.org);
		const second = all.find((o) => o.name === SECOND);
		if (second && second.state !== 'pending_deletion') await rpc(page, 'werbot.v1.InstanceService/DeleteOrganization', { orgId: second.id });
		await removeFactors(page);
	});

	test('an owner exports, deletes and restores, and an instance admin suspends, blocks, resumes and deletes', async ({ page, browser }) => {
		test.setTimeout(300_000);
		await addVirtualAuthenticator(page);
		await page.goto('/login');
		await loginWithNext(page);
		await expect(page).toHaveURL('/');
		await page.goto('/profile/mfa');
		await page.getByRole('button', { name: en.mfa_passkey_add }).first().click();
		enrolled = true;
		await page.getByRole('dialog', { name: en.mfa_passkey_add }).getByRole('button', { name: en.mfa_passkey_add }).click();
		await expect(page.getByRole('cell', { name: en.mfa_passkey_default_name })).toBeVisible();

		// an organization of its own: an export counts against the organization for a day, and org-export.spec uses the first one's
		const { organization } = await rpc(page, 'werbot.v1.OrganizationService/CreateOrganization', { name: SECOND });
		await rpc(page, 'werbot.v1.AuthService/SwitchOrganization', { orgId: organization.id });

		await test.step('the owner exports', async () => {
			await page.goto(ORG_PAGE);
			await toolbar(page, en.orgdata_export_start).click();
			await page.getByRole('dialog', { name: en.orgdata_export_start }).getByRole('button', { name: en.orgdata_export_start, exact: true }).click();
			await expect(page.locator('main tbody tr').getByRole('link')).toBeVisible({ timeout: 60_000 });
		});

		await test.step('the owner deletes, signs in again and restores', async () => {
			// the long text stands on the page, the dialog has the short one
			for (const text of [en.orgdata_delete_if, en.orgdata_delete_signout, en.orgdata_delete_export, en.orgdata_delete_accounts, en.orgdata_delete_locked, en.orgdata_delete_bucket]) {
				await expect(page.locator('main').getByText(text)).toBeVisible();
			}
			await pageScreens(page, 'organization-page');
			await page.locator('main').evaluate((el) => el.scrollTo(0, el.scrollHeight));
			await pageScreens(page, 'organization-page-delete-section');
			await toolbar(page, en.orgdata_delete).click();
			const dialog = page.getByRole('dialog', { name: en.orgdata_delete });
			for (const text of [en.orgdata_delete_short_signout, en.orgdata_delete_short_export, en.orgdata_delete_short_accounts]) {
				await expect(dialog.getByText(text)).toBeVisible();
			}
			await expect(dialog.getByText(SECOND, { exact: true })).toBeVisible();
			// a name of 128 wide characters stays whole: on the smallest phone the dialog then scrolls a little
			await dialogScreens(page, en.orgdata_delete, 'delete-dialog', false);
			const confirm = dialog.getByRole('button', { name: en.orgdata_delete, exact: true });
			await dialog.getByLabel(en.org_create_name, { exact: true }).fill(SECOND.slice(1));
			await expect(confirm).toBeDisabled();
			await dialog.getByLabel(en.org_create_name, { exact: true }).fill(SECOND);
			await confirm.click();
			await expect(page).toHaveURL('/login');
			await expect(toast(page, en.orgdata_delete_done.split('{date}')[0])).toBeVisible();

			await signIn(page);
			await openOrg(page, SECOND);
			await page.goto('/');
			await expect(banner(page).getByText(en.banner_org_deletion_in[0].match['daysPlural=other'].replace('{days}', '30'))).toBeVisible();
			// on a page of the organization: the dashboard's heading does not cut a name of 128 characters
			await page.goto(ORG_PAGE);
			await expect(page.locator('main tbody tr').getByRole('link')).toBeVisible();
			await pageScreens(page, 'banner-pending');
			await banner(page).getByRole('button', { name: en.banner_org_restore }).click();
			await expect(toast(page, en.banner_org_restored)).toBeVisible();
			await expect(banner(page)).toHaveCount(0);
		});

		await test.step('the instance admin suspends the first organization, its member sees it, and resumes it', async () => {
			await page.goto(INSTANCE_PAGE);
			await act(page, OWNER.org, en.instance_orgs_suspend, en.instance_orgs_suspended, en.instance_orgs_state_suspended, 'suspend-dialog');
			await pageScreens(page, 'instance-suspended', true);

			const ctx = await browser.newContext();
			try {
				const bob = await ctx.newPage();
				await bob.goto('/login');
				await loginWithNext(bob, BOB);
				await expect(banner(bob).getByText(en.banner_org_suspended)).toBeVisible();
				await pageScreens(bob, 'banner-suspended');
				await bob.goto('/profile/keys');
				await bob.getByRole('button', { name: en.keys_add, exact: true }).first().click();
				const add = bob.getByRole('dialog', { name: en.keys_add });
				await add.getByLabel(en.keys_public_key).fill(ed25519HostKey().line);
				await add.getByRole('button', { name: en.keys_add, exact: true }).click();
				await expect(toast(bob, en.error_org_suspended)).toBeVisible();

				await act(page, OWNER.org, en.instance_orgs_resume, en.instance_orgs_resumed, en.instance_orgs_state_active);
				await bob.reload();
				await expect(banner(bob)).toHaveCount(0);
			} finally {
				await ctx.close();
			}
		});

		await test.step('an admin who suspended the own organization signs in again, resumes it and sees no banner', async () => {
			await openOrg(page, OWNER.org);
			await page.goto(INSTANCE_PAGE);
			await orgRow(page, OWNER.org).getByRole('button', { name: en.common_more }).click();
			await page.getByRole('menuitem', { name: en.instance_orgs_suspend, exact: true }).click();
			await page.getByRole('dialog', { name: en.instance_orgs_suspend }).getByRole('button', { name: en.instance_orgs_suspend, exact: true }).click();
			await expect(page).toHaveURL('/login');

			await signIn(page);
			await openOrg(page, OWNER.org);
			await page.goto(INSTANCE_PAGE);
			await expect(banner(page).getByText(en.banner_org_suspended)).toBeVisible();
			await act(page, OWNER.org, en.instance_orgs_resume, en.instance_orgs_resumed, en.instance_orgs_state_active);
			await expect(banner(page)).toHaveCount(0);
		});

		await test.step('the instance admin blocks the first organization, its member sees only why, and it is resumed', async () => {
			await openOrg(page, SECOND);
			await page.goto(INSTANCE_PAGE);
			await act(page, OWNER.org, en.instance_orgs_block, en.instance_orgs_blocked, en.instance_orgs_state_blocked, 'block-dialog');
			await pageScreens(page, 'instance-blocked', true);

			const ctx = await browser.newContext();
			try {
				const bob = await ctx.newPage();
				await bob.goto('/login');
				await loginWithNext(bob, BOB);
				await expect(bob).toHaveURL('/blocked');
				await expect(bob.getByRole('heading', { name: en.blocked_title })).toBeVisible();
				await expect(bob.getByText(en.blocked_text)).toBeVisible();
				await pageScreens(bob, 'blocked');
				await bob.goto('/resources');
				await expect(bob).toHaveURL('/blocked');
				await bob.goto('/profile');
				await expect(bob).toHaveURL('/profile');
				await expect(banner(bob).getByText(en.error_org_blocked)).toBeVisible();

				await act(page, OWNER.org, en.instance_orgs_resume, en.instance_orgs_resumed, en.instance_orgs_state_active);
				await bob.goto('/blocked');
				await expect(bob).toHaveURL('/');
			} finally {
				await ctx.close();
			}
		});

		await test.step('an admin whose own organization is blocked opens the console and resumes it', async () => {
			const { organizations: mine } = await rpc<{ organizations: Org[] }>(page, 'werbot.v1.AuthService/ListMyOrganizations', {});
			await rpc(page, 'werbot.v1.InstanceService/SuspendOrganization', { orgId: mine.find((o) => o.name === OWNER.org)!.id, closeReading: true });
			await openOrg(page, OWNER.org);
			await page.goto('/');
			await expect(page).toHaveURL('/blocked');
			await page.goto(INSTANCE_PAGE);
			await act(page, OWNER.org, en.instance_orgs_resume, en.instance_orgs_resumed, en.instance_orgs_state_active);
			await expect(banner(page)).toHaveCount(0);
		});

		await test.step('what an instance admin deleted, its owner cannot restore', async () => {
			await openOrg(page, OWNER.org);
			await page.goto(INSTANCE_PAGE);
			await act(page, SECOND, en.instance_orgs_delete, en.instance_orgs_deleted, en.instance_orgs_state_pending, 'instance-delete-dialog');
			await pageScreens(page, 'instance-pending', true);

			await openOrg(page, SECOND);
			await page.goto('/');
			await banner(page).getByRole('button', { name: en.banner_org_restore }).click();
			await expect(toast(page, en.error_org_restore_admin_only)).toBeVisible();
			await expect(banner(page).getByRole('button', { name: en.banner_org_restore })).toBeVisible();
		});
	});
});

test('with a frozen plan a removal says that nothing can be added back', async ({ page }) => {
	await page.goto('/login');
	await loginWithNext(page);
	await expect(page).toHaveURL('/');
	await openOrg(page, OWNER.org);
	// with rotation on the deletion dialog is at its longest
	await answer(page, '**/werbot.v1.SystemService/GetFeatures', GetFeaturesResponseSchema, () => ({ planState: 'frozen', features: ['rotation'] }));
	const note = page.getByRole('dialog').getByText(en.frozen_removal_note);

	await page.goto(ORG_PAGE);
	await toolbar(page, en.orgdata_delete).click();
	await expect(page.getByRole('dialog').getByText(en.orgdata_delete_short_rotation)).toBeVisible();
	await dialogScreens(page, en.orgdata_delete, 'delete-dialog-rotation');
	await page.getByRole('dialog').getByRole('button', { name: en.common_cancel }).click();

	await page.goto('/people/members');
	await page.getByRole('row').filter({ hasText: BOB.email }).getByRole('button', { name: en.common_more }).click();
	await page.getByRole('menuitem', { name: en.members_remove, exact: true }).click();
	await expect(note).toBeVisible();
	await dialogScreens(page, en.members_remove, 'frozen-remove-member');
	await page.getByRole('dialog').getByRole('button', { name: en.common_cancel }).click();

	// a token revoke has no question of its own: only a frozen plan asks, as no new token can be made
	const { gateways } = await rpc<{ gateways: Org[] }>(page, 'werbot.v1.GatewayService/ListGateways', {});
	await rpc(page, 'werbot.v1.GatewayService/CreateJoinToken', { gatewayId: gateways[0].id });
	await page.goto('/resources/gateways');
	await page.getByRole('button', { name: gateways[0].name, exact: true }).click();
	const drawer = page.getByRole('dialog', { name: gateways[0].name });
	const tokens = drawer.locator('section').filter({ has: page.getByRole('heading', { name: en.gateways_tokens_title }) });
	await tokens.getByRole('button', { name: en.common_more }).first().click();
	await page.getByRole('menuitem', { name: en.gateways_token_revoke, exact: true }).click();
	const ask = page.getByRole('dialog', { name: en.gateways_token_revoke });
	await expect(ask.getByText(en.frozen_removal_note)).toBeVisible();
	await dialogScreens(page, en.gateways_token_revoke, 'frozen-revoke-token');
	await ask.getByRole('button', { name: en.gateways_token_revoke, exact: true }).click();
	await expect(toast(page, en.gateways_token_revoked)).toBeVisible();
});
