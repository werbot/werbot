import { expect, test, type Locator, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { OWNER, loginAsOwner } from './support/auth';

const rail = (page: Page) => page.locator('aside.pm');

test('every section has a visible caption', async ({ page }) => {
	await loginAsOwner(page);
	for (const name of [en.nav_dashboard, en.nav_activity, en.nav_resources, en.nav_policies, en.nav_people, en.nav_settings])
		await expect(rail(page).getByText(name, { exact: true })).toBeVisible();
});

// where the first line of a title stands, and what its letters are drawn with
const lettering = (title: Locator) =>
	title.evaluate((el) => {
		const range = document.createRange();
		range.selectNodeContents(el);
		const { top, height } = range.getClientRects()[0];
		const s = getComputedStyle(el);
		return { top, height, font: [s.fontFamily, s.fontSize, s.fontWeight, s.letterSpacing, s.lineHeight] };
	});

test('the title of the section stands on one line with the title of the page', async ({ page }) => {
	await page.setViewportSize({ width: 1440, height: 900 });
	await loginAsOwner(page);
	for (const address of ['/instance/organizations', '/settings/usage']) {
		await page.goto(address);
		expect(await lettering(page.locator('.cc__title')), address).toEqual(await lettering(page.locator('.ph__title')));
	}
});

const paint = (item: Locator) =>
	item.evaluate((el) => {
		const s = getComputedStyle(el);
		return [s.backgroundColor, s.color, s.boxShadow];
	});

test('the profile is a tile of the rail', async ({ page }) => {
	await page.setViewportSize({ width: 1440, height: 900 });
	await loginAsOwner(page);
	const tile = rail(page).getByRole('button', { name: en.nav_profile });
	await expect(tile.getByText(en.nav_profile, { exact: true })).toBeVisible();
	expect(await tile.boundingBox()).toMatchObject({ width: 74, height: 52 });
	expect(await tile.locator('.miso-avatar').boundingBox()).toMatchObject({ width: 24, height: 24 });
	const active = await paint(rail(page).getByRole('link', { name: en.nav_dashboard, exact: true }));
	expect(await paint(tile)).not.toEqual(active);

	await tile.hover();
	await expect(rail(page).getByRole('tooltip')).toHaveText(OWNER.name);
	await expect(rail(page).getByRole('tooltip')).toBeVisible();

	// the keyboard comes from the last section and shows the ring of a section
	await rail(page).getByRole('link', { name: en.instance_title, exact: true }).focus();
	await page.keyboard.press('Tab');
	await expect(tile).toBeFocused();
	await expect(tile).toHaveCSS('outline-offset', '-2px');
	await expect(tile).toHaveCSS('outline-style', 'solid');

	await tile.click();
	await expect.poll(() => paint(tile)).toEqual(active);
	const menu = await page.locator('.pfm').boundingBox();
	expect(menu!.x).toBeGreaterThanOrEqual(84);
	await page.keyboard.press('Escape');
	await expect.poll(() => paint(tile)).not.toEqual(active);

	await page.goto('/profile/keys');
	await page.mouse.move(700, 300);
	await expect.poll(() => paint(tile)).toEqual(active);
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
	await page.goto('/people/sso');
	const last = page.getByRole('tab', { name: en.sso_require_mfa_all });
	await expect(last).toBeVisible();
	for (const title of [en.sso_require_mfa, en.settings_sso_enforced])
		expect.soft(await page.getByText(title, { exact: true }).evaluate((el) => el.scrollWidth - el.clientWidth), title).toBeLessThanOrEqual(0);
	const track = (await page.getByRole('tablist').filter({ has: last }).boundingBox())!;
	const option = (await last.boundingBox())!;
	expect(option.x + option.width).toBeLessThanOrEqual(track.x + track.width);
});

const notFound = (page: Page) => page.getByRole('heading', { level: 1, name: en.error_page_not_found, exact: true });
const home = (page: Page) => page.getByRole('button', { name: en.error_page_home, exact: true });

// an address of the old menu and one that never was
for (const address of ['/sessions', '/no/such/page']) {
	test(`${address} says that the page is not found and leads to the Dashboard`, async ({ page }) => {
		await loginAsOwner(page);
		await page.goto(address);
		await expect(notFound(page)).toBeVisible();
		await expect(page.getByRole('link', { name: 'Werbot', exact: true })).toHaveAttribute('href', '/');
		await home(page).click();
		await expect(page).toHaveURL('/');
		await expect(rail(page)).toBeVisible();
	});
}

test('signed out, the way back from an unknown address ends on the login page', async ({ page }) => {
	await page.goto('/gateways');
	await expect(notFound(page)).toBeVisible();
	await home(page).click();
	await expect(page).toHaveURL(/\/login(\?|$)/);
});

test('a page that fails to load shows no internal error', async ({ page }) => {
	await page.route('**/werbot.v1.AuthService/GetSetupState', (route) =>
		route.fulfill({ status: 500, json: { code: 'internal', message: 'secret detail' } })
	);
	await page.goto('/login');
	await expect(page.getByRole('heading', { level: 1, name: en.error_unknown, exact: true })).toBeVisible();
	await expect(home(page)).toBeVisible();
	await expect(page.getByText(/secret detail|internal/i)).toHaveCount(0);
});

const column = (page: Page) => page.locator('aside.cc');
const link = (box: Locator, name: string) => box.getByRole('link', { name, exact: true });

test.describe('narrow screen', () => {
	test.beforeEach(async ({ page }) => {
		await page.setViewportSize({ width: 390, height: 844 });
		await loginAsOwner(page);
	});

	test('the counters of the dashboard keep apart', async ({ page }) => {
		const items = page.locator('.pills__item');
		await expect(page.locator('.pills__num')).toHaveCount(3);
		// the texts that leave their own cell, and so reach over the divider or the next counter
		const spilled = () =>
			items.evaluateAll((cells) =>
				cells.flatMap((cell) => {
					const box = cell.getBoundingClientRect();
					return [...cell.children].flatMap((text) => {
						const range = document.createRange();
						range.selectNodeContents(text);
						const out = [...range.getClientRects()].some((r) => r.left < box.left - 0.5 || r.right > box.right + 0.5);
						return out ? [text.textContent] : [];
					});
				})
			);
		for (const width of [390, 360]) {
			await page.setViewportSize({ width, height: 844 });
			expect.soft(await spilled(), `${width} px`).toEqual([]);
			const tops = await page.locator('.pills__num').evaluateAll((nums) => nums.map((n) => n.getBoundingClientRect().top));
			expect.soft(new Set(tops).size, `${width} px, numbers of one row level: ${tops}`).toBe(1);
		}
		// an installation larger than this one
		await page.locator('.pills__num').evaluateAll((nums) => nums.forEach((n, i) => (n.textContent = ['21', '1250', '12/12'][i])));
		expect.soft(await spilled(), 'large values').toEqual([]);
		// a gateway away adds a fourth counter
		await items.first().evaluate((el) => el.after(el.cloneNode(true)));
		expect.soft(await spilled(), 'four counters').toEqual([]);
	});

	test('a section opens its column over the page, an item closes it', async ({ page }) => {
		await expect(column(page)).toBeHidden();
		await link(rail(page), en.nav_settings).click();
		await expect(page).toHaveURL(/\/settings$/);
		await expect(link(column(page), en.nav_group_general)).toBeFocused();
		await link(column(page), en.settings_usage_title).click();
		await expect(page).toHaveURL(/\/settings\/usage$/);
		await expect(column(page)).toBeHidden();
	});

	test('Escape, the backdrop and back close the column', async ({ page }) => {
		const settings = link(rail(page), en.nav_settings);
		await settings.click();
		await expect(column(page)).toBeVisible();
		await page.keyboard.press('Escape');
		await expect(column(page)).toBeHidden();
		await expect(settings).toBeFocused();
		await settings.click();
		await expect(column(page)).toBeVisible();
		await page.mouse.click(380, 400);
		await expect(column(page)).toBeHidden();
		await link(rail(page), en.nav_people).click();
		await expect(page).toHaveURL(/\/people\/members$/);
		await page.goBack();
		await expect(column(page)).toBeHidden();
	});

	test('the focus follows the section picked while a column is open', async ({ page }) => {
		await link(rail(page), en.nav_settings).click();
		await expect(link(column(page), en.nav_group_general)).toBeFocused();
		await link(rail(page), en.nav_people).click();
		await expect(link(column(page), en.nav_members)).toBeFocused();
	});

	test('the profile menu leaves no column behind', async ({ page }) => {
		await link(rail(page), en.nav_settings).click();
		await expect(column(page)).toBeVisible();
		await rail(page).getByRole('button', { name: en.nav_profile }).click();
		await expect(column(page)).toBeHidden();
		await page.getByRole('menuitem', { name: en.nav_keys, exact: true }).click();
		await expect(page).toHaveURL(/\/profile\/keys$/);
		await expect(column(page)).toBeHidden();
		await expect(page.locator('main')).not.toHaveAttribute('inert');
	});

	test('a click on the current section leaves the focus in the column', async ({ page }) => {
		await page.goto('/settings');
		// the router writes the history entry, then takes the focus away and finishes in the same task
		const navigated = page.evaluate(
			() => new Promise<void>((done) => navigation.addEventListener('currententrychange', () => setTimeout(done), { once: true }))
		);
		await link(rail(page), en.nav_settings).click();
		await navigated;
		await expect(link(column(page), en.nav_group_general)).toBeFocused();
	});

	test('the dashboard and the logo leave the page usable', async ({ page }) => {
		const main = page.locator('main');
		for (const target of [link(rail(page), en.nav_dashboard), rail(page).getByRole('link', { name: 'Werbot' })]) {
			await page.goto('/settings');
			// a column that only flashes while the next page loads counts too
			await main.evaluate((el) =>
				new MutationObserver(() => {
					if (el.hasAttribute('inert')) el.setAttribute('data-was-inert', '');
				}).observe(el, { attributeFilter: ['inert'] })
			);
			await target.click();
			await expect(page).toHaveURL('/');
			await expect(column(page)).toBeHidden();
			await expect(main).not.toHaveAttribute('inert');
			await expect(main).not.toHaveAttribute('data-was-inert');
		}
	});

	test('a wider window gives the page back', async ({ page }) => {
		await link(rail(page), en.nav_settings).click();
		await expect(page.locator('main')).toHaveAttribute('inert');
		await page.setViewportSize({ width: 1280, height: 844 });
		await expect(page.locator('main')).not.toHaveAttribute('inert');
		await expect(column(page)).toBeVisible();
		await page.setViewportSize({ width: 390, height: 844 });
		// two frames: the change of the media query is delivered with a frame
		await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
		await expect(column(page)).toBeHidden();
		await expect(page.locator('main')).not.toHaveAttribute('inert');
	});

	test('a link opened in a new tab leaves this page alone', async ({ page }) => {
		await page.goto('/settings');
		const newTab = { modifiers: ['ControlOrMeta' as const] };
		// the section shown comes last: a pick of it would open its column here
		for (const name of [en.nav_people, en.nav_settings]) {
			await link(rail(page), name).click(newTab);
			await expect(page).toHaveURL(/\/settings$/);
			await expect(column(page)).toBeHidden();
			await expect(page.locator('main')).not.toHaveAttribute('inert');
		}
		await link(rail(page), en.nav_settings).click();
		await link(column(page), en.settings_usage_title).click(newTab);
		await expect(column(page)).toBeVisible();
	});
});
