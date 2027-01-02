import { fromBinary, toBinary } from '@bufbuild/protobuf';
import { expect, test, type Locator, type Page, type Route } from '@playwright/test';
import { GetSessionResponseSchema } from '../src/lib/gen/werbot/v1/auth_pb';
import { GetFeaturesResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import { Role } from '../src/lib/gen/werbot/v1/user_pb';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, OWNER, loginAsOwner, loginWithNext } from './support/auth';
import { answer } from './support/rpc';
import { shot } from './support/screens';
import { column, rail } from './support/shell';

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
	// the last one has crumbs above its title
	for (const address of ['/instance/organizations', '/settings/usage', '/resources/gateways/new']) {
		await page.goto(address);
		expect(await lettering(page.locator('.cc__title')), address).toEqual(await lettering(page.locator('.ph__title')));
	}
});

// a full limit of the plan is a banner: one for people, a second one for agents. The e2e server has no plan, so the
// answer of GetFeatures is made here
const fullLimits = (page: Page, count: 1 | 2) =>
	answer(page, '**/werbot.v1.SystemService/GetFeatures', GetFeaturesResponseSchema, () => ({
		plan: 'free',
		planState: 'free',
		// no agents' limit leaves the people's banner alone
		planLimits: { active_humans: 5n, ...(count === 2 && { active_agents: 5n }) },
		usagePeriod: { humans: 5n, agents: 5n }
	}));

for (const count of [1, 2] as const) {
	test(`the terminal ends inside the window under ${count} banner(s)`, async ({ page }) => {
		await page.setViewportSize({ width: 1440, height: 900 });
		await loginAsOwner(page);
		await fullLimits(page, count);
		// no such resource: the stream closes, and the screen has its place all the same
		await page.goto('/terminal/e2e-no-such-resource');
		await expect(page.locator('.banners .miso-banner')).toHaveCount(count);
		await expect(page.getByRole('button', { name: en.terminal_reconnect })).toBeVisible();
		// the window shrinks and grows under the open terminal
		for (const size of [{ width: 1440, height: 900 }, { width: 1440, height: 600 }, { width: 390, height: 844 }, { width: 1440, height: 900 }]) {
			await page.setViewportSize(size);
			const where = `${size.width}x${size.height}`;
			const bottom = async () => {
				const box = (await page.getByTestId('xterm').boundingBox())!;
				return box.y + box.height;
			};
			await expect.poll(bottom, { message: `the bottom of the terminal, ${where}` }).toBeLessThanOrEqual(size.height);
			// it takes the height that is left, not less
			await expect.poll(bottom, { message: `the bottom of the terminal, ${where}` }).toBeGreaterThan(size.height - 40);
			const scrolls = () => page.locator('main').evaluate((el) => el.scrollHeight - el.clientHeight);
			await expect.poll(scrolls, { message: `the page scrolls, ${where}` }).toBeLessThanOrEqual(0);
		}
	});
}

test('a banner stands above the column and the page, and their titles stay level', async ({ page }) => {
	await page.setViewportSize({ width: 1440, height: 900 });
	await loginAsOwner(page);
	await fullLimits(page, 1);
	await page.goto('/activity/sessions');
	const banner = page.locator('.miso-banner').filter({ hasText: en.limits_banner_active_humans.replace('{used}', '5').replace('{max}', '5') });
	await expect(banner).toBeVisible();
	const box = async (l: Locator) => (await l.boundingBox())!;

	const right = (b: { x: number; width: number }) => b.x + b.width;
	const across = await box(banner);
	const menu = await box(rail(page));
	expect(across.x).toBe(right(menu) + 24);
	expect(right(across)).toBe(1440 - 24);
	expect((await box(column(page))).y).toBeGreaterThan(across.y + across.height);
	expect(await lettering(page.locator('.cc__title'))).toEqual(await lettering(page.locator('.ph__title')));
	const main = await box(page.locator('main'));
	expect(main.y + main.height).toBe(900);

	await page.setViewportSize({ width: 390, height: 844 });
	const narrow = await box(banner);
	expect(right(narrow)).toBe(390 - 24);
	const work = await box(page.locator('main'));
	expect(work.x).toBe(right(await box(rail(page))));
	expect(right(work)).toBe(390);
	expect(work.y).toBeGreaterThanOrEqual(narrow.y + narrow.height);
	expect(work.y + work.height).toBe(844);
	// the column lies over the page and the banner, from the top of the window
	await rail(page).getByRole('link', { name: en.nav_activity, exact: true }).click();
	await expect(column(page)).toBeVisible();
	expect((await box(column(page))).y).toBe(0);
	await expect(page.locator('.banners')).toHaveAttribute('inert');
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

test('the profile menu dims and blurs the page, and the rail stays clear and clickable', async ({ page }) => {
	await loginAsOwner(page);
	for (const [width, height] of [[1440, 900], [390, 844]]) {
		await page.setViewportSize({ width, height });
		await page.goto('/profile/keys');
		await rail(page).getByRole('button', { name: en.nav_profile }).click();
		const backdrop = page.locator('.pfm__backdrop');
		await expect(backdrop).toHaveCSS('backdrop-filter', 'blur(2px)');
		await expect(backdrop).toHaveCSS('opacity', '1');
		const colors = await backdrop.evaluate((el) => {
			// the ground of a dialog, as the browser computes it
			const probe = el.parentElement!.appendChild(document.createElement('div'));
			probe.style.background = 'var(--miso-overlay)';
			const overlay = getComputedStyle(probe).backgroundColor;
			probe.remove();
			return { own: getComputedStyle(el).backgroundColor, overlay };
		});
		expect(colors.own).toBe(colors.overlay);
		expect(colors.own).not.toBe('rgba(0, 0, 0, 0)');
		expect(await backdrop.boundingBox()).toEqual({ x: 84, y: 0, width: width - 84, height });
		await shot(page, `sdd/plan-web-navigation/screens/u2-profile-menu-${width}.png`);
		// a click on the rail reaches the rail
		await rail(page).getByRole('link', { name: en.nav_dashboard, exact: true }).click();
		await expect(page).toHaveURL('/');
		await expect(backdrop).toHaveCount(0);
	}
});

test('a terminal marks Resources in the rail and keeps its width', async ({ page }) => {
	await page.setViewportSize({ width: 1440, height: 900 });
	await loginAsOwner(page);
	// no such resource: the page stands all the same
	await page.goto('/terminal/e2e-no-such-resource');
	await expect(rail(page).getByRole('link', { name: en.nav_resources, exact: true })).toHaveAttribute('aria-current', 'page');
	await expect(rail(page).locator('[aria-current="page"]')).toHaveCount(1);
	await expect(page.getByRole('button', { name: en.terminal_reconnect })).toBeVisible();
	// no column of the section: the page has all that the rail leaves
	await expect(column(page)).toHaveCount(0);
	expect(await page.locator('main').boundingBox()).toMatchObject({ x: 84, width: 1440 - 84 });
	await shot(page, 'sdd/plan-web-navigation/screens/u2-terminal-1440.png');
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

test('a failed load shows its message in the same place on a form page and on a list page', async ({ page }) => {
	await page.setViewportSize({ width: 1440, height: 900 });
	await loginAsOwner(page);
	const places = [];
	for (const [address, method] of [['/settings', 'SettingsService/GetSettings'], ['/policies/approvals', 'ApprovalPolicyService/ListApprovalPolicies']]) {
		await page.route(`**/werbot.v1.${method}`, (route) => route.fulfill({ status: 500, json: { code: 'internal', message: 'down' } }));
		await page.goto(address);
		const message = page.locator('main .miso-empty');
		await expect(message).toContainText(en.common_load_failed);
		const box = (await message.boundingBox())!;
		const area = (await page.locator('main').boundingBox())!;
		expect.soft(Math.abs(box.x + box.width / 2 - (area.x + area.width / 2)), `${address}, in the middle of the work area`).toBeLessThanOrEqual(1);
		places.push(box);
	}
	const [form, list] = places;
	expect(Math.abs(form.x - list.x), 'x').toBeLessThanOrEqual(1);
	expect(Math.abs(form.y - list.y), 'y').toBeLessThanOrEqual(1);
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

test('a member who types the address of a page of managers lands on the dashboard', async ({ page }) => {
	await page.goto('/login');
	await loginWithNext(page, BOB);
	await expect(page).toHaveURL('/');
	const refused: string[] = [];
	page.on('response', (res) => {
		if (res.url().includes('/werbot.') && !res.ok()) refused.push(`${res.status()} ${res.url()}`);
	});
	const asked: string[] = [];
	page.on('request', (req) => asked.push(req.url()));
	for (const address of ['/people/members', '/policies/commands', '/activity/audit', '/activity/locks', '/resources', '/settings', '/settings/organization']) {
		await page.goto(address);
		await expect(page, address).toHaveURL('/');
		await expect(page.getByRole('heading', { name: en.dashboard_recent_sessions })).toBeVisible();
		await page.waitForLoadState('networkidle');
	}
	// the cards of the dashboard offer a member no way to the list of resources
	await expect(page.locator('main a[href="/resources"]')).toHaveCount(0);
	expect(refused).toEqual([]);
	await expect(page.locator('.miso-toast')).toHaveCount(0);

	// the crumb back to the list is text for a member
	await page.goto('/apps/authorize');
	await page.waitForLoadState('networkidle');
	await expect(page.getByRole('navigation', { name: 'Breadcrumb' })).toContainText(en.resources_title);
	await expect(page.locator('main a[href="/resources"]')).toHaveCount(0);
	// a link inside the app to such a page leads there too and asks it nothing, also when it is clicked again while the
	// first navigation still runs
	asked.length = 0;
	await page.evaluate(() => {
		const a = Object.assign(document.createElement('a'), { href: '/resources' });
		document.querySelector('main')!.append(a);
		a.click();
		a.click();
	});
	await expect(page.getByRole('heading', { name: en.dashboard_recent_sessions })).toBeVisible();
	await page.waitForLoadState('networkidle');
	await expect(page).toHaveURL('/');
	expect(asked.filter((url) => url.endsWith('/ListResources'))).toEqual([]);
});

test('a second page of managers, reached while the way to the dashboard is open, leads there too', async ({ page }) => {
	await page.goto('/login');
	await loginWithNext(page, BOB);
	await expect(page).toHaveURL('/');
	// entered by another page than the dashboard, whose code is not loaded then
	await page.goto('/profile');
	await page.waitForLoadState('networkidle');
	// the code of a page waits until it is let through
	let held: Route[] = [];
	await page.route('**/_app/immutable/nodes/*.js', (route) => void held.push(route));
	const asked = async () => {
		await expect.poll(() => held.length).toBeGreaterThan(0);
		return held.splice(0);
	};
	const through = (routes: Route[]) => Promise.all(routes.map((route) => route.continue()));
	const follow = (href: string) =>
		page.evaluate((href) => {
			const a = Object.assign(document.createElement('a'), { href });
			document.querySelector('main')!.append(a);
			a.click();
		}, href);

	await follow('/resources');
	await through(await asked());
	await expect(page).toHaveURL('/resources');
	const dashboard = await asked();
	await follow('/settings');
	await through(await asked());
	await expect(page).toHaveURL('/settings');
	await through(dashboard);
	await expect(page).toHaveURL('/');
	await expect(page.getByRole('heading', { name: en.dashboard_recent_sessions })).toBeVisible();
});

test('after the role changed without a reload, back leads past the pages of managers', async ({ page }) => {
	await loginAsOwner(page);
	let member = false;
	await page.route('**/werbot.v1.AuthService/GetSession', async (route) => {
		const response = await route.fetch();
		if (!member) return route.fulfill({ response });
		const session = fromBinary(GetSessionResponseSchema, await response.body());
		session.role = Role.MEMBER;
		await route.fulfill({ response, body: Buffer.from(toBinary(GetSessionResponseSchema, session)) });
	});
	await page.goto('/');
	for (const section of [en.nav_activity, en.nav_resources, en.nav_settings]) await rail(page).getByRole('link', { name: section, exact: true }).click();
	await expect(page).toHaveURL(/\/settings$/);
	member = true;
	// the usage page asks for the features again: the layout loads anew and learns the role
	await column(page).getByRole('link', { name: en.settings_usage_title, exact: true }).click();
	await expect(page).toHaveURL('/');
	const asked: string[] = [];
	page.on('request', (req) => asked.push(req.url()));
	// the settings and the resources lead to the dashboard and leave the history as long as it was
	for (const _ of ['settings', 'resources']) {
		await page.goBack();
		await expect(page).toHaveURL('/');
		await page.waitForLoadState('networkidle');
	}
	await page.goBack();
	await expect(page).toHaveURL('/activity/sessions');
	expect(asked.filter((url) => url.endsWith('/ListResources'))).toEqual([]);
});
