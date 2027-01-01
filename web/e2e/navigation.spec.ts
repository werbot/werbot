import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { OWNER, loginAsOwner } from './support/auth';

const rail = (page: Page) => page.locator('aside.pm');

test('every section has a visible caption', async ({ page }) => {
	await loginAsOwner(page);
	for (const name of [en.nav_dashboard, en.nav_activity, en.nav_resources, en.nav_policies, en.nav_people, en.nav_settings])
		await expect(rail(page).getByText(name, { exact: true })).toBeVisible();
});

test('on a low screen the sections scroll and the avatar stays', async ({ page }) => {
	await page.setViewportSize({ width: 844, height: 390 });
	await loginAsOwner(page);
	await expect(rail(page).getByRole('button', { name: en.nav_profile })).toBeInViewport({ ratio: 1 });
	const settings = rail(page).getByRole('link', { name: en.nav_settings, exact: true });
	await settings.scrollIntoViewIfNeeded();
	await expect(settings).toBeInViewport({ ratio: 1 });
});

test('the profile menu lists every page of the profile', async ({ page }) => {
	await page.setViewportSize({ width: 390, height: 844 });
	await loginAsOwner(page);
	await rail(page).getByRole('button', { name: en.nav_profile }).click();
	for (const name of [en.nav_account, en.nav_keys, en.nav_mfa, en.cli_sessions_title])
		await expect(page.getByRole('menuitem', { name, exact: true })).toBeInViewport({ ratio: 1 });
});

test('on a low screen the whole profile menu is reachable', async ({ page }) => {
	await page.setViewportSize({ width: 844, height: 390 });
	await loginAsOwner(page);
	await rail(page).getByRole('button', { name: en.nav_profile }).click();
	// the organizations arrive after the menu opens and make it taller
	await expect(page.getByRole('group', { name: en.org_switch_label })).toBeVisible();
	const menu = page.locator('.pfm');
	for (const target of [menu.getByText(OWNER.name, { exact: true }), menu.getByRole('menuitem', { name: en.auth_logout })]) {
		await target.scrollIntoViewIfNeeded();
		await expect(target).toBeInViewport({ ratio: 1 });
	}
});

test('the cards of single sign-on are not cut on a narrow screen', async ({ page }) => {
	await page.setViewportSize({ width: 390, height: 844 });
	await loginAsOwner(page);
	await page.goto('/settings/sso');
	const last = page.getByRole('tab', { name: en.sso_require_mfa_all });
	await expect(last).toBeVisible();
	for (const title of [en.sso_require_mfa, en.settings_sso_enforced])
		expect.soft(await page.getByText(title, { exact: true }).evaluate((el) => el.scrollWidth - el.clientWidth), title).toBeLessThanOrEqual(0);
	const track = (await page.getByRole('tablist').filter({ has: last }).boundingBox())!;
	const option = (await last.boundingBox())!;
	expect(option.x + option.width).toBeLessThanOrEqual(track.x + track.width);
});
