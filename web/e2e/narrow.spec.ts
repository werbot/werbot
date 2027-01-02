import { expect, test, type Locator, type Page } from '@playwright/test';
import { ListEventsResponseSchema } from '../src/lib/gen/werbot/v1/audit_pb';
import { ListClassRulesResponseSchema, ListCommandRulesResponseSchema } from '../src/lib/gen/werbot/v1/policy_pb';
import { ListSessionsResponseSchema } from '../src/lib/gen/werbot/v1/session_pb';
import { SupportAccessServiceListRequestsResponseSchema } from '../src/lib/gen/werbot/v1/support_access_pb';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { openMore, openNew } from './support/resources';
import { answer, removeNamed, rpc } from './support/rpc';
import { column, rail } from './support/shell';
const WIDTHS = [390, 360];
const RESOURCE = 'uia-narrow-resource-with-a-long-name';
// the pages that the test has rows for: each shows a table
const FILLED = ['/resources', '/resources/gateways', '/policies/commands', '/activity/audit', '/people/members'];
const PAGES = [
	'/activity/sessions', '/activity/requests', '/activity/agents', '/activity/locks', '/activity/audit',
	'/resources', '/resources/presets', '/resources/gateways', '/resources/gateways/new', '/resources/hosts', '/resources/hosts/tokens', '/resources/secret-stores', '/resources/ca',
	'/policies/approvals', '/policies/mfa', '/policies/commands', '/policies/commands?tab=classes', '/policies/paths', '/policies/terminal', '/policies/custom',
	'/people/members', '/people/teams', '/people/sso', '/people/domains',
	'/settings', '/settings/usage', '/settings/support-access', '/settings/audit-export', '/settings/organization',
	'/instance/organizations', '/instance/settings', '/instance/audit', '/instance/users', '/instance/support-access',
	'/profile', '/profile/keys', '/profile/mfa', '/profile/cli-sessions'
];

// what of the header leaves the work area or is cut, and whether the work area or the page scrolls sideways
const spills = (page: Page) =>
	page.evaluate(() => {
		const main = document.querySelector('main')!;
		const left = main.getBoundingClientRect().left;
		const out: string[] = [];
		for (const el of main.querySelectorAll<HTMLElement>('.ph__title, .ph__toolbar > *, .ph__toolbar button, .ph__crumbs a, .ph__crumbs span')) {
			const r = el.getBoundingClientRect();
			if (r.width && (r.left < left - 0.5 || r.right > left + main.clientWidth + 0.5)) out.push(`past the edge: ${el.textContent}`);
		}
		for (const el of main.querySelectorAll<HTMLElement>('.ph__title, .ph__toolbar button')) {
			if (el.scrollWidth > el.clientWidth) out.push(`cut: ${el.textContent}`);
		}
		if (main.scrollWidth > main.clientWidth) out.push(`main scrolls sideways by ${main.scrollWidth - main.clientWidth}`);
		if (document.documentElement.scrollWidth > innerWidth) out.push('the page scrolls sideways');
		return out;
	});

// for each table: whether a box of its own, inside the work area, scrolls it, and by how much it is wider than that box
const tables = (page: Page) =>
	page.locator('main table').evaluateAll((list) =>
		list.map((table) => {
			const main = document.querySelector('main')!;
			let box = table.parentElement!;
			while (box !== main && !['auto', 'scroll'].includes(getComputedStyle(box).overflowX)) box = box.parentElement!;
			return {
				own: box !== main && box.getBoundingClientRect().right <= main.getBoundingClientRect().right + 0.5,
				over: box.scrollWidth - box.clientWidth
			};
		})
	);

async function open(page: Page, address: string) {
	await page.goto(address);
	await page.waitForLoadState('networkidle');
	await expect(page.locator('main .miso-skeleton')).toHaveCount(0);
}

test('headers and tables stay inside a narrow screen', async ({ page }) => {
	test.setTimeout(240_000);
	await page.setViewportSize({ width: 390, height: 844 });
	await loginAsOwner(page);
	// the embedded gateway registers its "local" pool shortly after the server starts
	const pool = async () =>
		((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(pool, { timeout: 30_000 }).toBeTruthy();
	// a rule, so that the page of the command rules offers every button of its header
	await answer(page, '**/werbot.v1.PolicyService/ListCommandRules', ListCommandRulesResponseSchema, () => ({ rules: [{ id: '1', name: 'uia-rule' }] }));
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: RESOURCE,
		type: 'ssh',
		gatewayId: (await pool()).id,
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
	});
	const tabs = ['settings', 'credentials', 'rules', 'access', 'host_key'].map((tab) => `/resources/${resource.id}?tab=${tab}`);
	try {
		for (const width of WIDTHS) {
			await page.setViewportSize({ width, height: 844 });
			for (const address of [...PAGES, ...tabs]) {
				await open(page, address);
				expect.soft(await spills(page), `${address}, ${width} px`).toEqual([]);
				if (address.endsWith('tab=rules')) {
					for (const name of [en.rules_networks, en.rules_countries]) {
						const title = page.locator('.miso-settings-card__name').getByText(name, { exact: true });
						// neither cut by the switch beside it nor broken inside the word
						const whole = await title.evaluate((el) => el.scrollWidth <= el.clientWidth && el.clientHeight < 2 * parseFloat(getComputedStyle(el).lineHeight));
						expect.soft(whole, `${name}, ${width} px`).toBe(true);
					}
				}
				const found = await tables(page);
				if (FILLED.includes(address)) expect.soft(found.length, `tables of ${address}, ${width} px`).toBeGreaterThan(0);
				for (const table of found) expect.soft(table.own, `a table of ${address}, ${width} px`).toBe(true);
			}
		}

		await open(page, '/resources');
		await expect(page.getByRole('button', { name: en.resources_new })).toBeInViewport({ ratio: 1 });
		await open(page, '/policies/commands');
		for (const name of [en.policies_commands_preset_allowlist, en.policies_commands_new])
			await expect(page.getByRole('button', { name, exact: true })).toBeInViewport({ ratio: 1 });

		// a table wider than the screen scrolls to its last column
		await open(page, '/activity/audit');
		expect((await tables(page))[0].over).toBeGreaterThan(0);
		const last = page.locator('main thead th').last();
		await expect(last).not.toBeInViewport({ ratio: 1 });
		await last.scrollIntoViewIfNeeded();
		await expect(last).toBeInViewport({ ratio: 0.99 });
		expect(await spills(page)).toEqual([]);

		// a long log in the middle of its pages: the row of page numbers wraps
		await answer(page, '**/werbot.v1.AuditService/ListEvents', ListEventsResponseSchema, () => ({ total: 1000, events: [{ id: '1', action: 'uia.event' }] }));
		await open(page, '/activity/audit?page=10');
		await expect(page.getByRole('navigation', { name: en.pagination_label })).toBeVisible();
		expect(await spills(page)).toEqual([]);
	} finally {
		await removeNamed(page, 'ResourceService', 'Resource', 'resources', RESOURCE);
	}
});

test('on a narrow screen the dashboard shows the kind of a session and the way to each list whole', async ({ page }) => {
	await page.setViewportSize({ width: 390, height: 844 });
	await loginAsOwner(page);
	const userLogin = 'a.person.with.a.very.long.login.name';
	await answer(page, '**/werbot.v1.SessionService/ListSessions', ListSessionsResponseSchema, () => ({
		total: 2,
		sessions: ['kubernetes', 'postgres'].map((kind, i) => ({ id: `${i}`, resourceName: RESOURCE, userLogin, kind, startedAt: { seconds: 1_700_000_000n } }))
	}));
	for (const width of WIDTHS) {
		await page.setViewportSize({ width, height: 844 });
		await open(page, '/');
		const recent = page.locator('.card').filter({ has: page.getByRole('heading', { name: en.dashboard_recent_sessions }) });
		const badges = recent.locator('.miso-label');
		await expect(badges).toHaveCount(2);
		// a badge that a box around it cuts
		const cut = await badges.evaluateAll((list) =>
			list.flatMap((badge) => {
				const r = badge.getBoundingClientRect();
				for (let box = badge.parentElement!; !box.classList.contains('card'); box = box.parentElement!) {
					const b = box.getBoundingClientRect();
					if (getComputedStyle(box).overflowX !== 'visible' && (r.left < b.left - 0.5 || r.right > b.right + 0.5)) return [badge.textContent];
				}
				return [];
			})
		);
		expect.soft(cut, `${width} px`).toEqual([]);
		const chevrons = await page.locator('.card__more').evaluateAll((list) =>
			list.filter((a) => a.getBoundingClientRect().right > a.closest('.card')!.getBoundingClientRect().right).map((a) => a.getAttribute('aria-label'))
		);
		expect.soft(chevrons, `${width} px`).toEqual([]);
	}
});

test('the form of a new class, opened from the empty list, stays inside a narrow screen', async ({ page }) => {
	await page.setViewportSize({ width: 390, height: 844 });
	await loginAsOwner(page);
	await answer(page, '**/werbot.v1.PolicyService/ListClassRules', ListClassRulesResponseSchema, () => ({}));
	await open(page, '/policies/commands?tab=classes');
	await page.getByRole('button', { name: en.policies_class_rules_add }).click();
	const drawer = page.locator('.miso-drawer');
	// it slides in from the right: measured where it comes to rest
	await drawer.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)));
	const box = (await drawer.boundingBox())!;
	expect(box.x).toBeGreaterThanOrEqual(0);
	expect(box.x + box.width).toBeLessThanOrEqual(390);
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

// the styles of the dashboard stay loaded after a move inside the app: they must not reach the lines of another page
test('Support access, opened from the dashboard, keeps who asked on lines of their own', async ({ page }) => {
	await page.setViewportSize({ width: 390, height: 844 });
	await loginAsOwner(page);
	const asked = { id: '1', status: 'pending', requesterName: 'Ann (a.person.with.a.very.long.login.name)', requesterEmail: 'ann@example.com', mspName: 'Northwind' };
	await answer(page, '**/werbot.v1.SupportAccessService/ListRequests', SupportAccessServiceListRequestsResponseSchema, () => ({ requests: [asked] }));
	await open(page, '/');
	await link(rail(page), en.nav_settings).click();
	await link(column(page), en.support_access_title).click();
	const row = page.locator('main tbody tr').first();
	const login = row.locator('bdi.login');
	const email = row.locator('.email').last();
	await expect(email).toHaveText(asked.requesterEmail);
	const above = (await login.boundingBox())!;
	expect((await email.boundingBox())!.y).toBeGreaterThanOrEqual(above.y + above.height - 1);
	expect(await login.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
});

test('the login of who asks for support access is not broken letter by letter', async ({ page }) => {
	await page.setViewportSize({ width: 390, height: 844 });
	await loginAsOwner(page);
	const asked = { id: '1', status: 'pending', requesterName: 'operator', reason: 'Help with the gateway setup of Acme, agreed on the phone this morning' };
	await answer(page, '**/werbot.v1.SupportAccessService/ListRequests', SupportAccessServiceListRequestsResponseSchema, () => ({ requests: [asked] }));
	await open(page, '/settings/support-access');
	const login = page.locator('main tbody bdi').first();
	await expect(login).toHaveText(asked.requesterName);
	// one line
	expect(await login.evaluate((el) => el.getClientRects().length)).toBe(1);

	// a pill with less room than its text keeps the text inside, and says it whole on hover
	const badge = page.locator('main tbody .miso-badge').first();
	const text = await badge.innerText();
	// a pill that holds its text has no title of its own: the one of an element around it shows
	await badge.scrollIntoViewIfNeeded();
	await badge.hover();
	await expect(badge).not.toHaveAttribute('title');
	await page.mouse.move(0, 0);
	await badge.evaluate((el) => (el.style.width = '30px'));
	expect(await badge.evaluate((el) => [getComputedStyle(el).overflowX, getComputedStyle(el).textOverflow])).toEqual(['hidden', 'ellipsis']);
	await badge.scrollIntoViewIfNeeded();
	await badge.hover();
	await expect(badge).toHaveAttribute('title', text);
});

test('two labels of a new resource read as two blocks on a narrow screen', async ({ page }) => {
	await page.setViewportSize({ width: 390, height: 844 });
	await loginAsOwner(page);
	await openNew(page);
	const dialog = page.getByRole('dialog', { name: en.resources_new });
	await openMore(page);
	for (let i = 0; i < 2; i++) await dialog.getByRole('button', { name: en.resources_label_add }).click();
	const box = async (l: Locator) => (await l.boundingBox())!;
	const value = await box(dialog.locator('.labels .field').nth(1));
	const remove = await box(dialog.getByRole('button', { name: en.resources_label_remove }).first());
	const next = await box(dialog.locator('.labels .field').nth(2));
	const inside = remove.y - (value.y + value.height);
	const between = next.y - (remove.y + remove.height);
	expect(between, `${between} px between two labels, ${inside} px inside one`).toBeGreaterThanOrEqual(2 * inside + 8);
	// Remove ends the block of its label
	expect(remove.x + remove.width).toBeCloseTo(value.x + value.width, 0);
});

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
