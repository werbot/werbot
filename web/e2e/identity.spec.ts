import { randomUUID } from 'node:crypto';
import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { choose } from './support/select';
import { BOB as bob, OWNER, loginAsOwner, loginWithNext } from './support/auth';
import { latestEmailLink } from './support/mail';

test.describe.serial('identity', () => {
	test('setup, logout, login', async ({ page }) => {
		await page.goto('/');
		await expect(page).toHaveURL(/\/setup$/);
		await page.getByLabel(en.field_email, { exact: true }).fill(OWNER.email);
		await page.getByLabel(en.field_login, { exact: true }).fill(OWNER.login);
		await page.getByLabel(en.field_name, { exact: true }).fill(OWNER.name);
		await page.getByLabel(en.field_password, { exact: true }).fill(OWNER.password);
		await page.getByLabel(en.field_org_name).fill(OWNER.org);
		await page.getByRole('button', { name: en.auth_setup_submit }).click();
		await expect(page).toHaveURL('/');
		await expect(page.locator('aside.pm').getByRole('link', { name: en.nav_settings, exact: true })).toBeVisible();
		await expect(page.getByRole('heading', { name: OWNER.org })).toBeVisible();
		await expect(page.getByRole('heading', { name: en.dashboard_recent_sessions })).toBeVisible();
		await expect(page.getByText(en.dashboard_no_sessions)).toBeVisible();

		await page.getByRole('button', { name: en.nav_profile }).click();
		await page.getByRole('menuitem', { name: en.auth_logout }).click();
		await expect(page).toHaveURL(/\/login$/);
		await loginAsOwner(page);
	});

	test('invite and accept', async ({ page, browser }) => {
		await loginAsOwner(page);
		await page.goto('/people/members');
		await page.getByRole('button', { name: en.members_invite, exact: true }).click();
		await page.getByLabel(en.field_email, { exact: true }).fill(bob.email);
		await page.getByRole('button', { name: en.members_invite_submit }).click();
		await expect(page.getByText(en.members_invites_title)).toBeVisible();

		const link = await latestEmailLink(bob.email, 'invite');
		const ctx = await browser.newContext();
		const bobPage = await ctx.newPage();
		await bobPage.goto(link);
		await bobPage.getByLabel(en.field_login, { exact: true }).fill(bob.login);
		await bobPage.getByLabel(en.field_name, { exact: true }).fill(bob.name);
		await bobPage.getByLabel(en.field_password, { exact: true }).fill(bob.password);
		await bobPage.getByRole('button', { name: en.invite_accept_submit }).click();
		await expect(bobPage).toHaveURL('/');
		await expect(bobPage.locator('aside.pm').getByRole('link', { name: en.nav_activity, exact: true })).toBeVisible();
		await expect(bobPage.locator('aside.pm').getByRole('link', { name: en.nav_settings, exact: true })).toBeHidden();
		await expect(bobPage.getByRole('heading', { name: en.dashboard_recent_sessions })).toBeVisible();
		await expect(bobPage.getByRole('heading', { name: en.dashboard_resource_health })).toBeHidden();
		await ctx.close();
	});

	test('identifier-first login', async ({ page }) => {
		await page.goto('/login?next=%2Fprofile');
		const email = page.getByLabel(en.field_email, { exact: true });
		const password = page.getByLabel(en.field_password, { exact: true });
		await expect(password).toHaveCount(0);
		await email.fill(bob.email);
		await page.getByRole('button', { name: en.auth_email_continue, exact: true }).click();

		// the email stays in the form for password managers; another email goes back to step one
		await expect(password).toBeVisible();
		await expect(email).toHaveValue(bob.email);
		await expect(email).toHaveAttribute('readonly', '');
		await expect(email).toHaveAttribute('autocomplete', 'username');
		// no provider is on the page, so the refusal names none
		await password.fill(`${bob.password}x`);
		await page.getByRole('button', { name: en.auth_login_submit, exact: true }).click();
		await expect(page.locator('.miso-toast').filter({ hasText: en.error_unauthenticated })).toBeVisible();
		await page.getByRole('button', { name: en.auth_other_email, exact: true }).click();
		await expect(password).toHaveCount(0);
		await expect(email).toBeEditable();

		await loginWithNext(page, bob);
		await expect(page).toHaveURL('/profile');
	});

	// a form provider link opens a form only for a provider of the signed-in user's organizations
	test('idp link of an unknown provider opens no form', async ({ page }) => {
		const link = `/login?idp=${randomUUID()}`;
		// without a session, then with one whose organizations have no such provider
		for (const signedIn of [false, true]) {
			if (signedIn) await loginAsOwner(page);
			// the page decides once ListMyOrganizations answers
			const answered = page.waitForResponse('**/werbot.v1.AuthService/ListMyOrganizations');
			await page.goto(link);
			expect((await answered).ok()).toBe(signedIn);
			await expect(page.getByLabel(en.field_email, { exact: true })).toBeVisible();
			await expect(page.getByLabel(en.field_login, { exact: true })).toHaveCount(0);
			await expect(page.locator('.miso-toast')).toHaveCount(0);
		}
	});

	test('create team and logout', async ({ page }) => {
		await loginAsOwner(page);
		await page.goto('/people/teams');
		await page.getByRole('button', { name: en.teams_new }).click();
		await page.getByLabel(en.teams_name).fill('ops');
		await page.getByRole('button', { name: en.teams_create_submit }).click();
		await expect(page.getByRole('button', { name: 'ops', exact: true })).toBeVisible();
		await page.getByRole('button', { name: 'ops', exact: true }).click();

		const drawer = page.getByRole('dialog');
		const members = drawer.getByRole('combobox', { name: en.members_title });
		await choose(members, bob.name);
		await expect(drawer.locator('.miso-chip', { hasText: bob.name })).toBeVisible();

		// the member goes by the cross, for good
		const removed = page.waitForResponse('**/werbot.v1.TeamService/RemoveTeamMember');
		await drawer.getByRole('button', { name: en.common_remove_named.replace('{name}', bob.name), exact: true }).click();
		expect((await removed).ok()).toBe(true);
		await expect(drawer.locator('.miso-chip')).toHaveCount(0);
		await page.reload();
		await page.getByRole('button', { name: 'ops', exact: true }).click();
		await expect(members).toBeVisible();
		await expect(drawer.locator('.miso-chip')).toHaveCount(0);

		// a short list takes the focus and the arrows move in it; Escape gives the focus back
		const options = page.getByRole('option');
		await members.press('Enter');
		await expect(options.first()).toBeFocused();
		await page.keyboard.press('End');
		await expect(options.last()).toBeFocused();
		await page.keyboard.press('Home');
		await page.keyboard.press('ArrowDown');
		await expect(options.nth(1)).toBeFocused();
		await page.keyboard.press('Escape');
		await expect(page.getByRole('listbox')).toHaveCount(0);
		await expect(members).toBeFocused();
		// right after a pick the fading list takes no Escape: it closes the drawer
		await members.press('Enter');
		await page.keyboard.press('Enter');
		await page.keyboard.press('Escape');
		await expect(drawer).toHaveCount(0);

		await page.getByRole('button', { name: en.nav_profile }).click();
		await page.getByRole('menuitem', { name: en.auth_logout }).click();
		await expect(page).toHaveURL(/\/login$/);
		await page.goto('/people/teams');
		await expect(page).toHaveURL(/\/login\?next=%2Fpeople%2Fteams$/);
	});
});
