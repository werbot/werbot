import { expect, test, type Page } from '@playwright/test';
import { GetClientIPResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { openNew } from './support/resources';
import { answer, removeNamed, rpc } from './support/rpc';
import { shot } from './support/screens';

const RESOURCE = 'e2e-rules';

test.afterEach(async ({ page }) => {
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', RESOURCE);
});

/** Creates an SSH resource and opens its rules; returns its id. */
async function openRules(page: Page): Promise<string> {
	await loginAsOwner(page);
	await openNew(page);
	await page.getByLabel(en.resources_name).fill(RESOURCE);
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('10.0.0.8');
	await page.getByLabel(en.resources_ssh_login, { exact: true }).fill('root');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	const id = new URL(page.url()).pathname.split('/').pop()!;
	await page.getByRole('tab', { name: en.resources_tab_rules }).click();
	return id;
}

const networks = (page: Page) => {
	const input = page.getByRole('textbox', { name: en.rules_networks });
	const field = page.locator('.miso-tags').filter({ has: input });
	return { input, field, tags: field.locator('.miso-chip') };
};
const countries = (page: Page) => {
	const input = page.getByRole('combobox', { name: en.rules_countries, exact: true });
	return { input, tags: page.locator('.miso-tags').filter({ has: input }).locator('.miso-chip'), search: page.getByRole('textbox', { name: en.common_find }) };
};
const cross = (page: Page, name: string) => page.getByRole('button', { name: en.common_remove_named.replace('{name}', name), exact: true });

async function addNetworks(page: Page, ...values: string[]) {
	for (const value of values) {
		await networks(page).input.fill(value);
		await networks(page).input.press('Enter');
	}
}

test('a network goes in once as a tag, typed or pasted', async ({ page }) => {
	await openRules(page);
	const { input, tags } = networks(page);

	// masked to its network
	await addNetworks(page, '10.1.2.3/8', '10.0.0.0/8');
	await expect(tags).toHaveText(['10.0.0.0/8']);
	await addNetworks(page, '10.0.0/8');
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();
	await expect(input).toHaveValue('10.0.0/8');
	await input.fill('');

	// a pasted list adds every address of it; the rest stays in the field with the error
	await input.evaluate((el) => {
		const clipboardData = new DataTransfer();
		clipboardData.setData('text', '192.0.2.1, 198.51.100.0/24\nnonsense 2001:db8::/32');
		el.dispatchEvent(new ClipboardEvent('paste', { clipboardData, bubbles: true, cancelable: true }));
	});
	await expect(tags).toHaveText(['10.0.0.0/8', '192.0.2.1/32', '198.51.100.0/24', '2001:db8::/32']);
	await expect(input).toHaveValue('nonsense');
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();

	// leaving the field changes nothing on the page: a click elsewhere is never lost
	await input.fill('203.0.113.9');
	await input.press('Tab');
	await expect(tags).toHaveCount(4);
	await expect(input).toHaveValue('203.0.113.9');
	await page.getByRole('button', { name: en.rules_add_network }).click();
	await expect(tags).toHaveCount(5);
	await expect(input).toHaveValue('');
});

test('the address of the caller goes in as a network', async ({ page }) => {
	await openRules(page);
	const { input, tags } = networks(page);
	const mine = page.getByRole('button', { name: en.rules_my_ip });
	await addNetworks(page, '10.0.0.0/8');

	// an answer that is no address is an error at the field
	await page.route('**/werbot.v1.SystemService/GetClientIP', (route) => route.fulfill({ contentType: 'application/proto', body: Buffer.alloc(0) }));
	await mine.click();
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();
	await expect(tags).toHaveCount(1);
	// the error goes with the next answer that is an address; that of a wrong typed one stays
	await answer(page, '**/werbot.v1.SystemService/GetClientIP', GetClientIPResponseSchema, () => ({ ip: '198.51.100.9' }));
	await mine.click();
	await expect(tags).toHaveCount(2);
	await expect(page.getByText(en.rules_cidr_invalid)).toHaveCount(0);
	await cross(page, '198.51.100.9/32').click();
	await addNetworks(page, 'nonsense');
	await mine.click();
	await expect(tags).toHaveCount(2);
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();
	await expect(input).toHaveValue('nonsense');
});

test('the tags of the networks go by keyboard and pointer, the field says what it takes', async ({ page }) => {
	await page.setViewportSize({ width: 1440, height: 900 });
	await openRules(page);
	const { input, field, tags } = networks(page);

	// an example while the field is empty, a prompt after its tags, which takes no line of its own
	await expect(input).toHaveAttribute('placeholder', '10.0.0.0/8');
	const empty = (await field.boundingBox())!.height;
	await addNetworks(page, '10.0.0.0/8');
	await expect(input).toHaveAttribute('placeholder', en.rules_cidr_placeholder);
	expect((await field.boundingBox())!.height).toBe(empty);
	expect(await input.evaluate((el: HTMLInputElement) => {
		const context = document.createElement('canvas').getContext('2d')!;
		context.font = getComputedStyle(el).font;
		return context.measureText(el.placeholder).width - el.clientWidth;
	})).toBeLessThanOrEqual(0);

	await addNetworks(page, '192.0.2.1', '198.51.100.0/24', '2001:db8::/32', '203.0.113.9');
	// the focus moves on to the next tag, and from the last one to the field
	await cross(page, '192.0.2.1/32').press('Enter');
	await expect(cross(page, '198.51.100.0/24')).toBeFocused();
	await cross(page, '203.0.113.9/32').press('Enter');
	await expect(cross(page, '2001:db8::/32')).toBeFocused();
	// the text field of the networks comes after its tags
	await input.press('Shift+Tab');
	await expect(cross(page, '2001:db8::/32')).toBeFocused();
	// Backspace in the empty field takes the last one
	await input.press('Backspace');
	await expect(tags).toHaveText(['10.0.0.0/8', '198.51.100.0/24']);
	await cross(page, '198.51.100.0/24').click();
	await expect(tags).toHaveText(['10.0.0.0/8']);
	await cross(page, '10.0.0.0/8').press('Enter');
	await expect(tags).toHaveCount(0);
	await expect(input).toBeFocused();
});

test('countries are picked by name and go by keyboard', async ({ page }) => {
	await openRules(page);
	const { input, tags, search } = countries(page);
	const list = page.getByRole('listbox');

	// the search finds a country by name and no longer offers it once added
	await input.click();
	await search.fill('germ');
	await expect(page.getByRole('option')).toHaveText(['Germany (DE)']);
	await page.keyboard.press('Enter');
	await expect(list).toHaveCount(0);
	await expect(tags).toHaveText(['Germany (DE)']);
	await input.click();
	await search.fill('germ');
	await expect(page.getByText(en.common_nothing_found)).toBeVisible();
	await page.keyboard.press('Escape');
	await expect(list).toHaveCount(0);
	await expect(input).toBeFocused();

	// the field opens with Enter, Space and the down arrow; a tag goes in at the end
	for (const key of ['Enter', 'Space', 'ArrowDown']) {
		await input.press(key);
		await expect(search).toBeFocused();
		await page.keyboard.press('Escape');
		await expect(list).toHaveCount(0);
	}
	await input.press('Enter');
	await search.fill('france');
	await page.keyboard.press('Enter');
	await expect(tags).toHaveText(['Germany (DE)', 'France (FR)']);
	await expect(input).toBeFocused();
	// Tab reaches the field first, then the crosses of its tags
	await page.keyboard.press('Tab');
	await expect(cross(page, 'Germany (DE)')).toBeFocused();
	await cross(page, 'France (FR)').press('Enter');
	await expect(cross(page, 'Germany (DE)')).toBeFocused();
	await expect(tags).toHaveText(['Germany (DE)']);
	await cross(page, 'Germany (DE)').press('Enter');
	await expect(tags).toHaveCount(0);
	await expect(input).toBeFocused();
	// Tab closes the open list of several and goes on to what follows the field
	await input.press('Enter');
	await search.fill('germ');
	await page.keyboard.press('Enter');
	await input.press('Enter');
	await expect(search).toBeFocused();
	await page.keyboard.press('Tab');
	await expect(list).toHaveCount(0);
	await expect(cross(page, 'Germany (DE)')).toBeFocused();
});

test('a list opened again while it fades out starts anew', async ({ page }) => {
	await openRules(page);
	const { input, search } = countries(page);
	await input.click();
	await search.fill('germ');
	// closed and opened again a frame later, within the 120 ms of the fade
	await input.evaluate(async (el: HTMLElement) => {
		document.activeElement!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
		await new Promise((done) => requestAnimationFrame(done));
		el.click();
	});
	await expect(search).toBeFocused();
	await expect(search).toHaveValue('');
});

test('on a narrow screen the switch of a card goes under its title', async ({ page }) => {
	await openRules(page);
	const card = page.locator('.miso-settings-card__title').filter({ hasText: en.rules_countries });
	await page.setViewportSize({ width: 390, height: 844 });
	const title = card.locator('.miso-settings-card__in');
	// the title stays whole
	expect(await title.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
	const [above, below] = [(await title.boundingBox())!, (await card.locator('.miso-settings-card__actions').boundingBox())!];
	expect(below.y).toBeGreaterThanOrEqual(above.y + above.height);
	// a title without a blank stays inside its card, and the switch still goes under it
	await title.evaluate((el) => {
		const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
		let text = walker.nextNode()!;
		while (!text.textContent!.trim()) text = walker.nextNode()!;
		text.textContent = 'x'.repeat(80);
	});
	const long = page.locator('.miso-settings-card__title').filter({ hasText: 'x'.repeat(80) });
	expect(await long.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
	const [head, switcher] = [(await long.locator('.miso-settings-card__in').boundingBox())!, (await long.locator('.miso-settings-card__actions').boundingBox())!];
	expect(switcher.y).toBeGreaterThanOrEqual(head.y + head.height);
});

test('a schedule painted by dragging is saved with the networks and countries', async ({ page }) => {
	const resourceId = await openRules(page);
	const hour = (h: number) => page.getByRole('button', { name: `${en.rules_day_1} ${en.rules_hour.replace('{hour}', String(h))}`, exact: true });
	const centre = async (h: number) => {
		const box = (await hour(h).boundingBox())!;
		return [box.x + box.width / 2, box.y + box.height / 2] as const;
	};
	const drag = async (from: number, to: number) => {
		await hour(from).scrollIntoViewIfNeeded();
		await page.mouse.move(...(await centre(from)));
		await page.mouse.down();
		await page.mouse.move(...(await centre(to)), { steps: 12 });
		await page.mouse.up();
	};

	// a drag from an hour that is off turns every hour it crosses on
	await drag(9, 12);
	for (const h of [9, 10, 11, 12]) await expect(hour(h)).toHaveAttribute('aria-pressed', 'true');
	// a drag from an hour that is on turns them off
	await drag(9, 10);

	const { input: cidr, tags } = networks(page);
	await addNetworks(page, '10.0.0.0/8');
	await page.getByRole('tab', { name: en.rules_mode_deny }).first().click();
	const country = countries(page);
	await country.input.click();
	await country.search.fill('germ');
	await page.keyboard.press('Enter');
	await expect(country.tags).toHaveText(['Germany (DE)']);
	await shot(page, 'sdd/rules-ui/screens/rules-tab.png');

	// a typed address that is wrong stops the save, with the error at the field
	let saves = 0;
	page.on('request', (r) => void (r.url().endsWith('/werbot.v1.PolicyService/SetResourceRules') && saves++));
	const save = page.getByRole('button', { name: en.rules_save });
	await cidr.fill('10.0.0/8');
	await save.click();
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();
	await expect(cidr).toBeFocused();
	expect(saves).toBe(0);

	// a typed address goes into what is saved without Enter, with one click
	await cidr.fill('203.0.113.7');
	// the "Saved" toast of the new resource may still show: wait for the rules call itself
	const saved = page.waitForResponse((r) => r.url().endsWith('/werbot.v1.PolicyService/SetResourceRules'));
	await save.click();
	expect((await saved).ok()).toBe(true);
	await expect(page.getByText(en.common_saved).last()).toBeVisible();
	await expect(tags).toHaveText(['10.0.0.0/8', '203.0.113.7/32']);
	expect(saves).toBe(1);
	const rules = await rpc(page, 'werbot.v1.PolicyService/GetResourceRules', { resourceId });
	expect(rules.networks).toEqual([
		{ cidr: '10.0.0.0/8', effect: 'deny' },
		{ cidr: '203.0.113.7/32', effect: 'deny' }
	]);
	expect(rules.countries).toEqual([{ country: 'DE', effect: 'allow' }]);
	expect(rules.schedule).toEqual([
		{ weekday: 1, hour: 11 },
		{ weekday: 1, hour: 12 }
	]);
});
