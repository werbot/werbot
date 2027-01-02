import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { fits } from './support/dialog';
import { expectNoModalScroll, openMore, openNew } from './support/resources';
import { shot } from './support/screens';
import { choose } from './support/select';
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
	// the heading says where this is: no path beside it
	await expect(dialog).toHaveAccessibleDescription('');
	await dialog.getByRole('button', { name: en.resources_category_containers, exact: true }).click();
	await expect(tile(en.resources_group_types, en.resources_type_kubernetes)).toBeVisible();
	await expect(dialog.getByRole('heading', { level: 3 })).toHaveText([en.resources_group_types]);
});

for (const size of [LAPTOP, { width: 390, height: 844 }, { width: 360, height: 780 }]) {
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

// the path stands in the line of the title: no row of its own over the tiles, and nothing of it on the first step
for (const size of [LAPTOP, { width: 390, height: 844 }, { width: 360, height: 780 }]) {
	test(`the path of a new resource stands in the line of the title, ${size.width} px`, async ({ page }) => {
		const dialog = await openWindow(page, size);
		const header = dialog.locator('.miso-modal__header');
		const height = async () => (await header.boundingBox())!.height;
		const line = await height();
		const picture = (step: number) => shot(page, `sdd/plan-web-navigation/screens/u1-new-step${step}-${size.width}.png`);
		await picture(1);
		// the first heading follows the title at once
		const heading = (await dialog.getByRole('heading', { level: 3 }).first().boundingBox())!;
		expect(heading.y - ((await header.boundingBox())!.y + line)).toBeLessThanOrEqual(16);
		await expect(dialog.getByRole('button', { name: en.resources_back, exact: true })).toHaveCount(0);

		await dialog.getByRole('button', { name: en.resources_category_databases, exact: true }).click();
		await expect(header).toContainText(en.resources_category_databases);
		await expect(dialog).toHaveAccessibleDescription(en.resources_category_databases);
		await expect(dialog.locator('.miso-modal__buttons').getByRole('button', { name: en.resources_back, exact: true })).toBeVisible();
		expect(await height()).toBe(line);
		await picture(2);
		await dialog.getByRole('button', { name: en.resources_type_postgres, exact: true }).click();
		await expect(dialog).toHaveAccessibleDescription(`${en.resources_category_databases} / ${en.resources_type_postgres}`);
		expect(await height()).toBe(line);
		const footer = dialog.locator('.miso-modal__buttons');
		await expect(footer.getByRole('button', { name: en.resources_back, exact: true })).toBeVisible();
		await expect(footer.getByRole('button', { name: en.resources_save, exact: true })).toBeVisible();
		await picture(3);
	});
}

test('the rare fields of a new resource are folded, and open by themselves when one is wrong on Save', async ({ page }) => {
	const dialog = await openWindow(page);
	await openNew(page, en.resources_type_postgres, en.resources_category_databases);
	const more = dialog.locator('details');
	const summary = more.locator('summary', { hasText: en.resources_more_settings });
	const ca = dialog.getByLabel(en.resources_postgres_ca_pem);
	const idle = dialog.getByLabel(en.resources_idle_timeout);
	for (const name of [en.resources_name, en.resources_ssh_host, en.resources_ssh_port, en.resources_postgres_username, en.resources_postgres_database])
		await expect(dialog.getByLabel(name, { exact: true })).toBeVisible();
	await expect(ca).toBeHidden();
	await expect(idle).toBeHidden();
	await expect(dialog.getByRole('button', { name: en.resources_label_add })).toBeHidden();
	await fits(page, en.resources_new, LAPTOP);
	await shot(page, 'sdd/plan-web-navigation/screens/u1-postgres-collapsed.png');

	await dialog.getByLabel(en.resources_name).fill('e2e-more');
	await dialog.getByLabel(en.resources_ssh_host, { exact: true }).fill('db.invalid');
	await dialog.getByLabel(en.resources_postgres_username, { exact: true }).fill('svc');
	await summary.click();
	await expect(ca).toBeVisible();
	await shot(page, 'sdd/plan-web-navigation/screens/u1-postgres-open.png');
	// out of range: Save stays enabled, and the browser needs the field in sight
	await idle.fill('0');
	await summary.click();
	await expect(idle).toBeHidden();
	await dialog.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(idle).toBeVisible();
	await expect(idle).toBeFocused();
	await expect(idle).toHaveValue('0');
	await idle.fill('');

	// a required certificate disables Save: the part does not fold over the reason
	await choose(dialog.getByLabel(en.resources_postgres_sslmode, { exact: true }), en.resources_postgres_ssl_verify_ca);
	await expect(dialog.getByRole('button', { name: en.resources_save, exact: true })).toBeDisabled();
	await summary.click();
	await expect(dialog.getByLabel(en.resources_postgres_ca_pem_required)).toBeVisible();
	await choose(dialog.getByLabel(en.resources_postgres_sslmode, { exact: true }), en.resources_postgres_ssl_disable);
	await summary.click();
	await expect(idle).toBeHidden();

	// what was typed in the folded part is saved
	await summary.click();
	await idle.fill('7');
	await summary.click();
	await dialog.getByLabel(en.resources_ssh_host, { exact: true }).press('Enter');
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	await page.getByRole('tab', { name: en.resources_tab_settings }).click();
	await expect(page.getByLabel(en.resources_idle_timeout)).toHaveValue('7');
	// the settings of a resource show everything
	await expect(page.locator('details')).toHaveCount(0);
	await expect(page.getByLabel(en.resources_postgres_allowed_databases)).toBeVisible();
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', 'e2e-more');
});

test('no type of a new resource scrolls a laptop screen while the rare fields are folded', async ({ page }) => {
	test.setTimeout(120_000);
	const dialog = await openWindow(page);
	const tiles = dialog.getByRole('group').getByRole('button');
	const categories = await tiles.allInnerTexts();
	for (const category of categories) {
		await dialog.getByRole('button', { name: category, exact: true }).click();
		await expect(dialog.getByRole('button', { name: en.resources_back, exact: true })).toBeVisible();
		const types = await tiles.count();
		for (let i = 0; i < types; i++) {
			const type = await tiles.nth(i).innerText();
			await tiles.nth(i).click();
			await expect(dialog.getByLabel(en.resources_name, { exact: true }), type).toBeVisible();
			await expect(dialog.locator('details'), type).not.toHaveAttribute('open');
			// the pool list has arrived once Save or the reason against it stands
			await page.waitForLoadState('networkidle');
			await fits(page, en.resources_new, LAPTOP);
			await dialog.getByRole('button', { name: en.resources_back, exact: true }).click();
		}
		await dialog.getByRole('button', { name: en.resources_back, exact: true }).click();
	}
});

// what is wrong in the folded part disables Save: the field says why, and the part does not fold over it
for (const { type, category, label, bad, error } of [
	{ type: en.resources_type_mongodb, category: en.resources_category_databases, label: en.resources_secret_tables, bad: 'tokens', error: en.resources_mongodb_secret_tables_invalid },
	{ type: en.resources_type_mcp, category: en.resources_category_applications, label: en.resources_mcp_tool_classes, bad: 'delete_*', error: en.resources_mcp_tool_classes_invalid }
]) {
	test(`a wrong ${label} of a new ${type} resource says why Save is disabled`, async ({ page }) => {
		const dialog = await openWindow(page);
		await openNew(page, type, category);
		await openMore(page);
		const field = dialog.getByLabel(label, { exact: true });
		await field.fill(bad);
		await expect(dialog.getByText(error)).toBeVisible();
		await expect(field).toHaveAttribute('aria-invalid', 'true');
		await expect(dialog.getByRole('button', { name: en.resources_save, exact: true })).toBeDisabled();
		await dialog.locator('summary', { hasText: en.resources_more_settings }).click();
		await expect(field).toBeVisible();
	});
}
