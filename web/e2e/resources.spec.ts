import { expect, test, type Page, type Route } from '@playwright/test';
import { GetClientIPResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import en from '../messages/en.json' with { type: 'json' };
import { choose } from './support/select';
import { OWNER, loginAsOwner } from './support/auth';
import { openNew } from './support/resources';
import { answer, removeNamed, rpc } from './support/rpc';
import { shot } from './support/screens';

const secret = 'e2e-secret-value';

// a failed step leaves the remote forwarding or the schedule resource behind
test.afterEach(async ({ page }) => {
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', 'e2e-ssh-r');
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', 'e2e-sched');
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', 'e2e-ssh-ca');
});

test('resource, credential, rule, binding and access check', async ({ page }) => {
	await loginAsOwner(page);
	await openNew(page);
	await page.getByLabel(en.resources_name).fill('e2e-ssh');
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('10.0.0.5');
	await page.getByLabel(en.resources_ssh_login, { exact: true }).fill('root');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);

	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await page.getByLabel(en.cred_kind_password, { exact: true }).fill(secret);
	await page.getByRole('button', { name: en.cred_save }).click();
	await expect(page.getByText(en.cred_set_password)).toBeVisible();
	await page.reload();
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await expect(page.getByText(en.cred_set_password)).toBeVisible();
	await expect(page.locator('body')).not.toContainText(secret);
	await expect(page.locator('input').evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value))).resolves.not.toContain(secret);
	// the DB-IP credit shows only where its data is used, not on every page
	await expect(page.getByRole('link', { name: en.geoip_attribution })).toHaveCount(0);

	await page.getByRole('tab', { name: en.resources_tab_rules }).click();
	await expect(page.getByRole('link', { name: en.geoip_attribution })).toHaveAttribute('href', 'https://db-ip.com');
	await page.getByRole('button', { name: en.rules_add_network }).click();
	await page.getByRole('textbox', { name: en.rules_networks }).fill('10.0.0.0/8');
	await page.getByRole('textbox', { name: en.rules_networks }).press('Enter');
	await page.getByRole('button', { name: en.rules_save }).click();
	await expect(page.getByText(en.common_saved)).toBeVisible();

	await page.getByRole('tab', { name: en.resources_tab_access }).click();
	await choose(page.getByLabel(en.access_subject, { exact: true }), `${OWNER.name} (${OWNER.login})`);
	await page.getByRole('button', { name: en.access_add }).click();
	await expect(page.getByRole('cell', { name: en.access_this_resource })).toBeVisible();

	// Tab closes an open list and goes on from its field: the closing list takes no focus
	const subject = page.getByLabel(en.access_subject, { exact: true });
	await subject.press('Enter');
	await expect(page.getByRole('listbox')).toBeVisible();
	await page.keyboard.press('Tab');
	await expect(page.getByRole('listbox')).toHaveCount(0);
	await expect(subject).not.toBeFocused();
	expect(await page.evaluate(() => document.activeElement === document.body || !!document.activeElement?.closest('.miso-dropdown__panel'))).toBe(false);

	await choose(page.getByLabel(en.access_user, { exact: true }), `${OWNER.name} (${OWNER.login})`);
	await page.getByLabel(en.access_check_ip).fill('10.1.2.3');
	await page.getByRole('button', { name: en.access_check_run }).click();
	await expect(page.getByText(en.access_allowed, { exact: true })).toBeVisible();
	await page.getByLabel(en.access_check_ip).fill('192.0.2.10');
	await page.getByRole('button', { name: en.access_check_run }).click();
	await expect(page.getByText(en.access_denied, { exact: true })).toBeVisible();
	await expect(page.getByText(/^rule:network:/)).toBeVisible();

	await expect(page.getByRole('link', { name: en.geoip_attribution })).toHaveAttribute('href', 'https://db-ip.com');
});

test('rules: schedule painted by dragging, networks and countries as tags', async ({ page }) => {
	await loginAsOwner(page);
	await openNew(page);
	await page.getByLabel(en.resources_name).fill('e2e-sched');
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('10.0.0.8');
	await page.getByLabel(en.resources_ssh_login, { exact: true }).fill('root');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	const resourceId = new URL(page.url()).pathname.split('/').pop();
	await page.getByRole('tab', { name: en.resources_tab_rules }).click();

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

	// a network goes in once, masked to its network, under the mode of the list
	const cidr = page.getByRole('textbox', { name: en.rules_networks });
	const tags = page.locator('.miso-tags').filter({ has: cidr }).locator('.miso-chip');
	const cross = (name: string) => page.getByRole('button', { name: en.common_remove_named.replace('{name}', name), exact: true });
	for (const value of ['10.1.2.3/8', '10.0.0.0/8']) {
		await cidr.fill(value);
		await cidr.press('Enter');
	}
	await expect(tags).toHaveText(['10.0.0.0/8']);
	await cidr.fill('10.0.0/8');
	await cidr.press('Enter');
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();
	await expect(cidr).toHaveValue('10.0.0/8');
	await cidr.fill('');

	// a pasted list adds every address of it; the rest stays in the field with the error
	await cidr.evaluate((input) => {
		const clipboardData = new DataTransfer();
		clipboardData.setData('text', '192.0.2.1, 198.51.100.0/24\nnonsense 2001:db8::/32');
		input.dispatchEvent(new ClipboardEvent('paste', { clipboardData, bubbles: true, cancelable: true }));
	});
	await expect(tags).toHaveText(['10.0.0.0/8', '192.0.2.1/32', '198.51.100.0/24', '2001:db8::/32']);
	await expect(cidr).toHaveValue('nonsense');
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();

	// leaving the field changes nothing on the page: a click elsewhere is never lost
	await cidr.fill('203.0.113.9');
	await cidr.press('Tab');
	await expect(tags).toHaveCount(4);
	await expect(cidr).toHaveValue('203.0.113.9');
	await page.getByRole('button', { name: en.rules_add_network }).click();
	await expect(tags).toHaveCount(5);
	await expect(cidr).toHaveValue('');

	// an answer to "my IP" that is no address is an error at the field
	await page.route('**/werbot.v1.SystemService/GetClientIP', (route) => route.fulfill({ contentType: 'application/proto', body: Buffer.alloc(0) }));
	await page.getByRole('button', { name: en.rules_my_ip }).click();
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();
	await expect(tags).toHaveCount(5);
	// the error goes with the next answer that is an address; that of a wrong typed one stays
	await answer(page, '**/werbot.v1.SystemService/GetClientIP', GetClientIPResponseSchema, () => ({ ip: '198.51.100.9' }));
	await page.getByRole('button', { name: en.rules_my_ip }).click();
	await expect(tags).toHaveCount(6);
	await expect(page.getByText(en.rules_cidr_invalid)).toHaveCount(0);
	await cross('198.51.100.9/32').click();
	await cidr.fill('nonsense');
	await cidr.press('Enter');
	await page.getByRole('button', { name: en.rules_my_ip }).click();
	await expect(tags).toHaveCount(6);
	await expect(page.getByText(en.rules_cidr_invalid)).toBeVisible();
	await cross('198.51.100.9/32').click();
	await cidr.fill('');

	// the focus moves on to the next tag, and from the last one to the field
	await cross('192.0.2.1/32').press('Enter');
	await expect(cross('198.51.100.0/24')).toBeFocused();
	await cross('203.0.113.9/32').press('Enter');
	await expect(cross('2001:db8::/32')).toBeFocused();
	// the text field of the networks comes after its tags
	await cidr.press('Shift+Tab');
	await expect(cross('2001:db8::/32')).toBeFocused();
	// Backspace in the empty field takes the last one
	await cidr.press('Backspace');
	await expect(tags).toHaveText(['10.0.0.0/8', '198.51.100.0/24']);
	await cross('198.51.100.0/24').click();
	await expect(tags).toHaveText(['10.0.0.0/8']);
	await cross('10.0.0.0/8').press('Enter');
	await expect(tags).toHaveCount(0);
	await expect(cidr).toBeFocused();
	await cidr.fill('10.0.0.0/8');
	await cidr.press('Enter');
	await page.getByRole('tab', { name: en.rules_mode_deny }).first().click();

	// the country search finds a country by name and no longer offers it once added
	const country = page.getByRole('combobox', { name: en.rules_countries, exact: true });
	await country.click();
	await page.getByRole('textbox', { name: en.common_find }).fill('germ');
	await expect(page.getByRole('option')).toHaveText(['Germany (DE)']);
	await page.keyboard.press('Enter');
	await expect(page.getByRole('listbox')).toHaveCount(0);
	const picked = page.locator('.miso-tags').filter({ has: country }).locator('.miso-chip');
	await expect(picked).toHaveText(['Germany (DE)']);
	await country.click();
	await page.getByRole('textbox', { name: en.common_find }).fill('germ');
	await expect(page.getByText(en.common_nothing_found)).toBeVisible();
	await page.keyboard.press('Escape');
	await expect(page.getByRole('listbox')).toHaveCount(0);
	await expect(country).toBeFocused();

	// the field opens with Enter, Space and the down arrow; a tag goes in at the end
	for (const key of ['Enter', 'Space', 'ArrowDown']) {
		await country.press(key);
		await expect(page.getByRole('textbox', { name: en.common_find })).toBeFocused();
		await page.keyboard.press('Escape');
		await expect(page.getByRole('listbox')).toHaveCount(0);
	}
	await country.press('Enter');
	await page.getByRole('textbox', { name: en.common_find }).fill('france');
	await page.keyboard.press('Enter');
	await expect(picked).toHaveText(['Germany (DE)', 'France (FR)']);
	await expect(country).toBeFocused();
	// Tab reaches the field first, then the crosses of its tags
	await page.keyboard.press('Tab');
	await expect(cross('Germany (DE)')).toBeFocused();
	await cross('France (FR)').press('Enter');
	await expect(cross('Germany (DE)')).toBeFocused();
	await expect(picked).toHaveText(['Germany (DE)']);
	await cross('Germany (DE)').press('Enter');
	await expect(picked).toHaveCount(0);
	await expect(country).toBeFocused();
	await country.press('Enter');
	await page.getByRole('textbox', { name: en.common_find }).fill('germ');
	await page.keyboard.press('Enter');
	// Tab closes the open list of several and goes on to what follows the field; a list reopened while it still fades
	// out would not take the focus again
	await expect(page.getByRole('listbox')).toHaveCount(0);
	await country.press('Enter');
	await expect(page.getByRole('textbox', { name: en.common_find })).toBeFocused();
	await page.keyboard.press('Tab');
	await expect(page.getByRole('listbox')).toHaveCount(0);
	await expect(cross('Germany (DE)')).toBeFocused();

	// on a narrow screen the switch of a card goes under its title, which stays whole
	const card = page.locator('.miso-settings-card__title').filter({ hasText: en.rules_countries });
	await page.setViewportSize({ width: 390, height: 844 });
	const title = card.locator('.miso-settings-card__in');
	expect(await title.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
	const [above, below] = [(await title.boundingBox())!, (await card.locator('.miso-settings-card__actions').boundingBox())!];
	expect(below.y).toBeGreaterThanOrEqual(above.y + above.height);
	// a title without a blank stays inside its card, and the switch still goes under it
	const words = await title.evaluate((el) => {
		const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
		let text = walker.nextNode()!;
		while (!text.textContent!.trim()) text = walker.nextNode()!;
		const before = text.textContent!;
		text.textContent = 'x'.repeat(80);
		return before;
	});
	const long = page.locator('.miso-settings-card__title').filter({ hasText: 'x'.repeat(80) });
	expect(await long.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
	const [head, switcher] = [(await long.locator('.miso-settings-card__in').boundingBox())!, (await long.locator('.miso-settings-card__actions').boundingBox())!];
	expect(switcher.y).toBeGreaterThanOrEqual(head.y + head.height);
	await long.evaluate((el, before) => {
		const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
		let text = walker.nextNode()!;
		while (!text.textContent!.startsWith('xxxx')) text = walker.nextNode()!;
		text.textContent = before;
	}, words);
	await page.setViewportSize({ width: 1280, height: 720 });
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
	const { schedule, networks, countries } = await rpc(page, 'werbot.v1.PolicyService/GetResourceRules', { resourceId });
	expect(networks).toEqual([
		{ cidr: '10.0.0.0/8', effect: 'deny' },
		{ cidr: '203.0.113.7/32', effect: 'deny' }
	]);
	expect(countries).toEqual([{ country: 'DE', effect: 'allow' }]);
	expect(schedule).toEqual([
		{ weekday: 1, hour: 11 },
		{ weekday: 1, hour: 12 }
	]);
});

test('open resource by keyboard', async ({ page }) => {
	await loginAsOwner(page);
	await openNew(page);
	await page.getByLabel(en.resources_name).fill('e2e-kbd');
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('10.0.0.7');
	await page.getByLabel(en.resources_ssh_login, { exact: true }).fill('root');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	const id = new URL(page.url()).pathname.split('/').pop();
	await page.goto('/resources');
	await page.getByRole('link', { name: 'e2e-kbd' }).focus();
	await page.keyboard.press('Enter');
	await expect(page).toHaveURL(new RegExp(`/resources/${id}$`));
});

test('ssh remote forwarding toggle is saved', async ({ page }) => {
	await loginAsOwner(page);
	await openNew(page);
	await page.getByLabel(en.resources_name).fill('e2e-ssh-r');
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('10.0.0.8');
	await page.getByLabel(en.resources_ssh_login, { exact: true }).fill('root');
	const toggle = page.getByRole('switch', { name: en.resources_ssh_remote_forwarding });
	await expect(toggle).not.toBeChecked();
	await toggle.locator('xpath=ancestor::label').click();
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	await page.reload();
	await expect(toggle).toBeChecked();
	await shot(page, 'sdd/stage15-wave1/screens/t12-resource-remote-forwarding.png');
	await page.getByRole('button', { name: en.resources_delete }).click();
	await page.getByRole('dialog').getByRole('button', { name: en.resources_delete }).click();
	await expect(page).toHaveURL(/\/resources$/);
});

test('ssh resource with a host certificate, an agent login and the ssh_ca credential', async ({ page }) => {
	await loginAsOwner(page);
	await openNew(page);
	await page.getByLabel(en.resources_name).fill('e2e-ssh-ca');
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('10.0.0.9');
	await page.getByLabel(en.resources_ssh_login, { exact: true }).fill('root');
	await page.getByLabel(en.resources_ssh_agent_login).fill('agent');
	const toggle = page.getByRole('switch', { name: en.resources_ssh_host_cert_required });
	await toggle.locator('xpath=ancestor::label').click();
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	await page.reload();
	await expect(toggle).toBeChecked();
	await expect(page.getByLabel(en.resources_ssh_agent_login)).toHaveValue('agent');

	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await choose(page.getByLabel(en.cred_kind, { exact: true }), en.cred_kind_ssh_ca);
	await expect(page.locator('form input[type=password], form textarea')).toHaveCount(0); // no value field
	await expect(page.getByText(en.resources_ssh_ca_hint)).toBeVisible();
	await expect(page.locator('code').filter({ hasText: /^ssh-ed25519 / })).toBeVisible(); // the target CA key
	await page.getByRole('button', { name: en.cred_save }).click();
	await expect(page.getByText(en.cred_set_ssh_ca)).toBeVisible();
	await shot(page, 'sdd/stage23-ssh-ca/screens/resource-ssh-ca.png');
	// through the full API path ssh_ca refuses any value
	const id = new URL(page.url()).pathname.split('/').pop();
	await expect(rpc(page, 'werbot.v1.ResourceService/SetCredential', { resourceId: id, kind: 'ssh_ca', value: btoa('x') })).rejects.toThrow(/ssh_ca takes no value/);
});

test('tcp resource with ports, port binding, hints and health', async ({ page }) => {
	await loginAsOwner(page);
	// the ssh -L hint needs the SSH address of the pool; without one only the client reaches it
	const { gateways } = await rpc(page, 'werbot.v1.GatewayService/ListGateways', {});
	await rpc(page, 'werbot.v1.GatewayService/UpdateGateway', { id: gateways.find((g: { name: string }) => g.name === 'local').id, sshAddress: '127.0.0.1:2222' });
	await openNew(page, en.resources_type_tcp);
	await page.getByLabel(en.resources_name).fill('e2e-tcp');
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('10.0.0.6');
	await page.getByLabel(en.resources_ports, { exact: true }).fill('0');
	await expect(page.getByText(en.resources_ports_invalid)).toBeVisible();
	await expect(page.getByRole('button', { name: en.resources_save, exact: true })).toBeDisabled();
	await page.getByLabel(en.resources_ports, { exact: true }).fill('22, 8000-8100');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	await expect(page.getByText(/^ssh -L <port>:e2e-tcp:<port> /)).toBeVisible();
	await expect(page.getByText(/^werbot connect --gateway /)).toBeVisible();

	await page.getByRole('tab', { name: en.resources_tab_access }).click();
	await choose(page.getByLabel(en.access_subject, { exact: true }), `${OWNER.name} (${OWNER.login})`);
	await page.getByLabel(en.access_ports).fill('22');
	await page.getByRole('button', { name: en.access_add }).click();
	await expect(page.getByRole('cell', { name: '22', exact: true })).toBeVisible();

	await page.goto('/resources');
	await expect(page.getByRole('row', { name: /e2e-tcp/ }).getByRole('img', { name: en.resources_health_unknown })).toBeVisible();
});

test.describe('pool list load on the resource form', () => {
	const listGateways = '**/werbot.v1.GatewayService/ListGateways';
	const fail = (route: Route, code: string) =>
		route.fulfill({ status: code === 'permission_denied' ? 403 : 500, contentType: 'application/json', body: JSON.stringify({ code, message: code }) });

	async function fillValid(page: Page) {
		await page.getByLabel(en.resources_name).fill('e2e-pool-load');
		await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('10.0.0.5');
		await page.getByLabel(en.resources_ssh_login, { exact: true }).fill('root');
	}

	test.beforeEach(async ({ page }) => {
		await loginAsOwner(page);
	});

	test('other error shows a banner', async ({ page }) => {
		await page.route(listGateways, (r) => fail(r, 'internal'));
		await openNew(page);
		await expect(page.getByText(en.error_unknown)).toBeVisible();
	});

	test('Save stays disabled until the pool list settles', async ({ page }) => {
		let release!: () => void;
		const gate = new Promise<void>((r) => (release = r));
		await page.route(listGateways, async (r) => {
			await gate;
			await r.continue();
		});
		await openNew(page);
		await fillValid(page);
		const save = page.getByRole('button', { name: en.resources_save, exact: true });
		await expect(save).toBeDisabled();
		release();
		await expect(save).toBeEnabled();
	});

	test('permission denied shows no banner and still saves', async ({ page }) => {
		await page.route(listGateways, (r) => fail(r, 'permission_denied'));
		await openNew(page);
		await fillValid(page);
		await expect(page.getByRole('button', { name: en.resources_save, exact: true })).toBeEnabled();
		await expect(page.getByText(en.error_permission_denied)).toHaveCount(0);
		await expect(page.getByText(en.error_unknown)).toHaveCount(0);
	});
});

test('mysql resource shows the connect hints', async ({ page }) => {
	await loginAsOwner(page);
	await openNew(page, en.resources_type_mysql, en.resources_category_databases);
	await page.getByLabel(en.resources_name).fill('e2e-mysql');
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('db.invalid');
	await page.getByLabel(en.resources_postgres_username, { exact: true }).fill('svc');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	await expect(page.locator('code', { hasText: 'mysql -h 127.0.0.1 -P 3306 --ssl-mode=DISABLED' })).toBeVisible();
	await expect(page.locator('code', { hasText: 'mariadb -h 127.0.0.1 -P 3306 --skip-ssl' })).toBeVisible();
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', 'e2e-mysql');
});
