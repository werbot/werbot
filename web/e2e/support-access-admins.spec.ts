import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginWithNext, OWNER } from './support/auth';
import { rpc } from './support/rpc';
import { grantAdmin, invite, newOrg, supportPerson, toast } from './support/support-access';
import { totp } from './support/totp';

test.afterEach(async ({ browser }) => {
	// the specs after this one make their organizations as the owner of the stand
	grantAdmin(OWNER.email);
	for (const context of browser.contexts()) await context.close();
});

const console_ = (page: Page) => page.getByRole('link', { name: en.instance_title, exact: true });
const rowOf = (page: Page, login: string) => page.getByRole('listitem').filter({ hasText: login });

async function takeAway(page: Page, login: string): Promise<void> {
	await rowOf(page, login).getByRole('button', { name: en.instance_admins_remove }).click();
	await page.getByRole('dialog', { name: en.instance_admins_remove }).getByRole('button', { name: en.instance_admins_remove }).click();
}

test('an instance admin takes the right from another one and from themselves, never from the last one', async ({ browser }) => {
	test.setTimeout(180_000); // compiles the fixture that grants the right
	// the session of the one who takes the right has no second factor yet: the authenticator is set up in another one
	const { owner: me } = await newOrg(browser, 'Support');
	grantAdmin(me.email);
	const elsewhere = await (await browser.newContext()).newPage();
	await elsewhere.goto('/login');
	await loginWithNext(elsewhere, me);
	await expect(elsewhere).toHaveURL('/');
	const { secret } = await rpc(elsewhere, 'werbot.v1.MFAService/EnrollTOTP', {});
	await rpc(elsewhere, 'werbot.v1.MFAService/ConfirmTOTP', { code: totp(secret) });
	const other = await supportPerson(browser);
	const page = me.page;

	await test.step('from another one, with the second factor of the step-up', async () => {
		await other.page.goto('/');
		await expect(console_(other.page)).toBeVisible();
		await page.goto('/instance/users');
		await expect(page.getByRole('link', { name: en.instance_admins_docs })).toHaveAttribute('href', /organizations\/#make-a-user-an-instance-admin$/);
		await expect(rowOf(page, me.login).getByText(en.instance_admins_you, { exact: true })).toBeVisible();
		await expect(rowOf(page, other.login).getByText(en.instance_admins_can, { exact: true })).toBeVisible();
		await rowOf(page, other.login).getByRole('button', { name: en.instance_admins_remove }).click();
		const w = page.getByRole('dialog', { name: en.instance_admins_remove });
		await expect(w.getByText(en.instance_admins_confirm)).toBeVisible();
		await w.getByRole('button', { name: en.instance_admins_remove }).click();
		const step = page.getByRole('dialog', { name: en.auth_mfa_title });
		// a code is accepted once, and the enrollment spent the one of this step
		await step.getByLabel(en.auth_mfa_totp_code).fill(totp(secret, Date.now() + 30_000));
		await step.getByRole('button', { name: en.auth_mfa_verify }).click();
		await toast(page, en.instance_admins_removed.replace('{login}', other.login));
		await expect(rowOf(page, other.login)).toHaveCount(0);
		await other.page.goto('/instance/users');
		await expect(other.page).toHaveURL('/');
		await expect(console_(other.page)).toHaveCount(0);
	});

	await test.step('the last one who can manage the installation keeps it', async () => {
		const { admins } = await rpc(page, 'werbot.v1.InstanceService/ListInstanceAdmins', { pageSize: 200 });
		for (const a of admins.filter((a: { login: string }) => a.login !== me.login)) {
			await rpc(page, 'werbot.v1.InstanceService/RemoveInstanceAdmin', { userId: a.id });
		}
		await page.reload();
		await takeAway(page, me.login);
		await toast(page, en.error_last_admin);
		await expect(page.getByRole('dialog', { name: en.instance_admins_remove }).getByText(en.instance_admins_confirm_self)).toBeVisible();
	});

	await test.step('from oneself: the console goes away without an error', async () => {
		grantAdmin(OWNER.email);
		await page.reload();
		await takeAway(page, me.login);
		await toast(page, en.instance_admins_removed_self);
		await expect(page).toHaveURL('/');
		await expect(console_(page)).toHaveCount(0);
		await expect(page.locator('.miso-toast--alert')).toHaveCount(0);
	});
});

test('a deleted account leaves the list of the admins; the own one ends at the sign-in', async ({ browser }) => {
	test.setTimeout(180_000);
	// members: the sole owner of an organization cannot be deleted
	const org = await newOrg(browser, 'Support');
	const other = await invite(browser, org, 'ROLE_MEMBER');
	const me = await invite(browser, org, 'ROLE_MEMBER');
	grantAdmin(other.email);
	grantAdmin(me.email);
	// the deletion needs a fresh second factor: this session has confirmed one
	const { secret } = await rpc(me.page, 'werbot.v1.MFAService/EnrollTOTP', {});
	await rpc(me.page, 'werbot.v1.MFAService/ConfirmTOTP', { code: totp(secret) });
	const page = me.page;
	const remove = async (email: string) => {
		await page.getByLabel(en.field_email, { exact: true }).fill(email);
		// the window has a button of the same words, also while it fades out
		await page.locator('form').getByRole('button', { name: en.instance_users_delete }).click();
		await page.getByRole('dialog', { name: en.instance_users_delete }).getByRole('button', { name: en.instance_users_delete }).click();
		await toast(page, en.instance_users_deleted);
	};

	await page.goto('/instance/users');
	await expect(rowOf(page, other.login)).toBeVisible();
	await remove(other.email);
	await expect(rowOf(page, other.login)).toHaveCount(0);

	await remove(me.email);
	await expect(page).toHaveURL(/\/login/);
	await expect(page.locator('.miso-toast--alert')).toHaveCount(0);
});
