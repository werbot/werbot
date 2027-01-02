import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { expectNoModalScroll } from './support/resources';
import { removeNamed, rpc } from './support/rpc';

const PRESET = 'e2e-tiles';
// longer than two lines of a tile
const PRESET_LABEL = 'E2E wiki of the platform engineering team and neighbours';

test.afterEach(async ({ page }) => {
	await removeNamed(page, 'ResourcePresetService', 'ResourcePreset', 'presets', PRESET);
});

const LAPTOP = { width: 1440, height: 900 };

// the fade and the scale of the dialog have ended, so the boxes are those that stay
async function openWindow(page: Page, size = LAPTOP) {
	await page.setViewportSize(size);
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
		displayName: PRESET_LABEL,
		defaultPorts: [{ port: 8080 }],
		category: 'applications'
	});
	const dialog = await openWindow(page);
	const tile = (group: string, name: string) => dialog.getByRole('group', { name: group, exact: true }).getByRole('button', { name, exact: true });

	await dialog.getByRole('button', { name: en.resources_category_applications, exact: true }).click();
	await expect(dialog.getByRole('heading', { level: 3 })).toHaveText([en.resources_group_types, en.resources_group_products, en.resources_group_presets]);
	await expect(tile(en.resources_group_types, en.resources_type_mcp)).toBeVisible();
	await expect(tile(en.resources_group_products, 'Grafana')).toBeVisible();
	// cut after two lines, whole in the title
	await expect(tile(en.resources_group_presets, PRESET_LABEL)).toHaveAttribute('title', PRESET_LABEL);
	// the density goes by all tiles of the step: the two connection types are as small as the products
	await expect(dialog.getByRole('group', { name: en.resources_group_types, exact: true })).toHaveClass(/grid--dense/);
	// one height for all tiles, also with a label of two lines, and the icons of a row on one line with room above
	const tiles = await dialog.locator('.grid--dense button').evaluateAll((list) =>
		list.map((el) => {
			const box = el.getBoundingClientRect();
			return { height: box.height, above: el.querySelector('svg')!.getBoundingClientRect().top - box.top };
		})
	);
	expect(new Set(tiles.map((t) => t.height)).size, `heights of the tiles: ${tiles.map((t) => t.height)}`).toBe(1);
	expect(new Set(tiles.map((t) => t.above)).size, `tops of the icons: ${tiles.map((t) => t.above)}`).toBe(1);
	expect(tiles[0].above).toBeGreaterThanOrEqual(12);
	// a laptop screen: neither the page nor the window scrolls
	expect(await page.evaluate(() => document.documentElement.scrollHeight - document.documentElement.clientHeight)).toBeLessThanOrEqual(0);
	await expectNoModalScroll(page);

	// one group has its heading too, and so have the categories
	await dialog.getByRole('button', { name: en.resources_back, exact: true }).click();
	await expect(dialog.getByRole('heading', { level: 3 })).toHaveText([en.resources_group_categories]);
	// the heading says where this is: no crumb repeats it
	await expect(dialog.getByRole('navigation', { name: 'Breadcrumb' })).toHaveCount(0);
	await dialog.getByRole('button', { name: en.resources_category_containers, exact: true }).click();
	await expect(tile(en.resources_group_types, en.resources_type_kubernetes)).toBeVisible();
	await expect(dialog.getByRole('heading', { level: 3 })).toHaveText([en.resources_group_types]);
});

for (const size of [LAPTOP, { width: 390, height: 844 }]) {
	test(`the first tile of a new resource stands at one height on every step, ${size.width} px`, async ({ page }) => {
		const dialog = await openWindow(page, size);
		const tiles = dialog.getByRole('group').first().getByRole('button');
		const y = async () => (await tiles.first().boundingBox())!.y;
		const first = await y();
		const categories = await tiles.allInnerTexts();
		expect(categories.length).toBeGreaterThan(3);
		for (const category of categories) {
			await dialog.getByRole('button', { name: category, exact: true }).click();
			await expect(dialog.getByRole('button', { name: en.resources_back, exact: true })).toBeVisible();
			expect.soft(await y(), category).toBe(first);
			await dialog.getByRole('button', { name: en.resources_back, exact: true }).click();
		}
	});
}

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
