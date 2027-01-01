import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';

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
