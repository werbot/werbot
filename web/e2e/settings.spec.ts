import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext } from './support/auth';
import { removeNamed, rpc } from './support/rpc';

// durations are text ("12h", "30d") since stage 10 (owner ruling O2): one style for all six fields
test('owner changes the CLI session idle timeout; a bad ceiling is refused', async ({ page }) => {
	await loginAsOwner(page);
	await page.locator('aside.pm').getByRole('link', { name: en.nav_settings, exact: true }).click();
	await page.locator('aside.cc').getByRole('link', { name: en.nav_group_general, exact: true }).click();
	await expect(page).toHaveURL(/\/settings$/);

	const ttl = page.getByLabel(en.settings_cli_session_ttl);
	const max = page.getByLabel(en.settings_cli_session_max);
	// one save bar for the page, shown only while something changed
	const save = page.getByRole('button', { name: en.settings_save });
	await expect(save).toHaveCount(0);
	await ttl.fill('12h');
	await save.click();
	await expect(page.getByText(en.settings_saved)).toBeVisible();
	await expect(save).toHaveCount(0);
	await page.reload();
	await expect(ttl).toHaveValue('12h');

	// a bad value says why at once and blocks the save
	const before = await max.inputValue();
	await max.fill('2x');
	await expect(page.getByText(en.common_duration_invalid)).toBeVisible();
	await expect(save).toBeDisabled();
	await max.fill('0s');
	await expect(page.getByText(en.settings_range.replace('{min}', '1d').replace('{max}', '90d'))).toBeVisible();
	await expect(save).toBeDisabled();
	await page.getByRole('button', { name: en.settings_discard }).click();
	await expect(max).toHaveValue(before);
	await expect(ttl).toHaveValue('12h');
});

test('a member has no Settings in the sidebar', async ({ page }) => {
	await page.goto('/login');
	await loginWithNext(page, BOB);
	await expect(page).toHaveURL('/');
	await page.goto('/profile');
	await expect(page.getByRole('link', { name: en.cli_sessions_title })).toBeVisible();
	await expect(page.locator('aside.pm').getByRole('link', { name: en.nav_settings, exact: true })).toHaveCount(0);
	await expect(page.locator('aside.cc').getByRole('link', { name: en.nav_group_general, exact: true })).toHaveCount(0);
});

// a failed step leaves its pool behind, and the resource specs count on a single pool
test.describe('pool address', () => {
	test.afterEach(async ({ page }) => {
		await removeNamed(page, 'GatewayService', 'Gateway', 'gateways', 'e2e-addr-pool');
	});

	test('pool SSH address persists; the host key is shown', async ({ page }) => {
		await loginAsOwner(page);
		await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: 'e2e-addr-pool' });
		await page.goto('/resources/gateways');

		const open = async () => {
			await page.getByRole('button', { name: 'e2e-addr-pool', exact: true }).click();
			return page.getByRole('dialog', { name: 'e2e-addr-pool', exact: true });
		};
		let drawer = await open();
		await expect(drawer.locator('code.host-key')).toHaveText(/^ssh-ed25519 /);
		await drawer.getByLabel(en.gateways_ssh_address_label).fill('127.0.0.1:2222');
		// wait for the update call itself, not for a toast
		const updated = page.waitForResponse((r) => r.url().endsWith('/werbot.v1.GatewayService/UpdateGateway'));
		// the apps domain card of the drawer has a Save of its own
		await drawer.locator('form', { has: page.getByLabel(en.gateways_ssh_address_label) }).getByRole('button', { name: en.gateways_ssh_address_save }).click();
		expect((await updated).ok()).toBe(true);

		await page.reload();
		drawer = await open();
		await expect(drawer.getByLabel(en.gateways_ssh_address_label)).toHaveValue('127.0.0.1:2222');

		await drawer.getByRole('button', { name: en.common_more }).click();
		await page.getByRole('menuitem', { name: en.gateways_delete }).click();
		await page.getByRole('dialog', { name: en.gateways_delete, exact: true }).getByRole('button', { name: en.gateways_delete }).click();
		await expect(drawer).toHaveCount(0);
	});
});

test('recording retention setting', async ({ page }) => {
	await loginAsOwner(page);
	await page.goto('/settings');
	const forever = page.getByRole('switch', { name: en.settings_recording_forever });
	const days = page.getByLabel(en.settings_recording_retention);
	const save = page.getByRole('button', { name: en.settings_save });
	// forever by default: no days field until the switch is off
	await expect(forever).toBeChecked();
	await expect(days).toHaveCount(0);
	await forever.locator('xpath=ancestor::label').click();
	await days.fill('0');
	await expect(page.getByText(en.settings_recording_retention_invalid)).toBeVisible();
	await expect(save).toBeDisabled();
	await days.fill('30');
	await save.click();
	await expect(page.getByText(en.settings_saved)).toBeVisible();
	await page.reload();
	await expect(forever).not.toBeChecked();
	await expect(days).toHaveValue('30');

	await forever.locator('xpath=ancestor::label').click();
	await expect(days).toHaveCount(0);
	await save.click();
	await expect(page.getByText(en.settings_saved).last()).toBeVisible();
	await page.reload();
	await expect(forever).toBeChecked();
});
