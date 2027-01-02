import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { expectNoModalScroll } from './support/resources';
import { removeNamed, rpc } from './support/rpc';

const PRESET = 'e2e-tiles';

test.afterEach(async ({ page }) => {
	await removeNamed(page, 'ResourcePresetService', 'ResourcePreset', 'presets', PRESET);
});

// the fade and the scale of the dialog have ended, so the boxes are those that stay
async function openWindow(page: Page) {
	await page.setViewportSize({ width: 1440, height: 900 });
	await loginAsOwner(page);
	await page.goto('/resources');
	await page.getByRole('button', { name: en.resources_new }).click();
	const dialog = page.getByRole('dialog', { name: en.resources_new });
	await expect(dialog.getByRole('button', { name: en.resources_category_applications, exact: true })).toBeVisible();
	await expect.poll(() => dialog.evaluate((el) => el.parentElement!.getAnimations({ subtree: true }).length)).toBe(0);
	return dialog;
}

test('the types of a new resource come in groups', async ({ page }) => {
	await loginAsOwner(page);
	await rpc(page, 'werbot.v1.ResourcePresetService/CreateResourcePreset', {
		name: PRESET,
		baseType: 'tcp',
		displayName: 'E2E wiki',
		defaultPorts: [{ port: 8080 }],
		category: 'applications'
	});
	const dialog = await openWindow(page);
	const tile = (group: string, name: string) => dialog.getByRole('group', { name: group, exact: true }).getByRole('button', { name, exact: true });

	await dialog.getByRole('button', { name: en.resources_category_applications, exact: true }).click();
	await expect(dialog.getByRole('heading', { level: 3 })).toHaveText([en.resources_group_types, en.resources_group_products, en.resources_group_presets]);
	await expect(tile(en.resources_group_types, en.resources_type_mcp)).toBeVisible();
	await expect(tile(en.resources_group_products, 'Grafana')).toBeVisible();
	await expect(tile(en.resources_group_presets, 'E2E wiki')).toBeVisible();
	// the density goes by all tiles of the step: the two connection types are as small as the products
	await expect(dialog.getByRole('group', { name: en.resources_group_types, exact: true })).toHaveClass(/grid--dense/);
	// a laptop screen: neither the page nor the window scrolls
	expect(await page.evaluate(() => document.documentElement.scrollHeight - document.documentElement.clientHeight)).toBeLessThanOrEqual(0);
	await expectNoModalScroll(page);

	// one group needs no heading
	await dialog.getByRole('button', { name: en.resources_back, exact: true }).click();
	await dialog.getByRole('button', { name: en.resources_category_containers, exact: true }).click();
	await expect(dialog.getByRole('button', { name: en.resources_type_kubernetes, exact: true })).toBeVisible();
	await expect(dialog.getByRole('heading', { level: 3 })).toHaveCount(0);
});

test('the tiles of a new resource stay in place with and without Back', async ({ page }) => {
	const dialog = await openWindow(page);
	// the row with the crumbs and what follows it
	const place = async () => ({
		row: (await dialog.locator('.steps').boundingBox())!.height,
		next: (await dialog.locator('.steps + *').boundingBox())!.y
	});
	const first = await place();
	for (const category of [en.resources_category_applications, en.resources_category_containers]) {
		await dialog.getByRole('button', { name: category, exact: true }).click();
		expect(await place()).toEqual(first);
		await dialog.getByRole('button', { name: en.resources_back, exact: true }).click();
		expect(await place()).toEqual(first);
	}
	// step 3 has its Back in the footer: the row keeps its height
	await dialog.getByRole('button', { name: en.resources_category_containers, exact: true }).click();
	await dialog.getByRole('button', { name: en.resources_type_kubernetes, exact: true }).click();
	await expect(dialog.getByLabel(en.resources_name)).toBeVisible();
	expect(await place()).toEqual(first);
});
