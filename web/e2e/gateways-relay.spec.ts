import { create, toBinary } from '@bufbuild/protobuf';
import { expect, test, type Locator, type Page, type Route } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { ListGatewaysResponseSchema } from '../src/lib/gen/werbot/v1/gateway_pb';
import { loginAsOwner } from './support/auth';
import { removeNamed, rpc } from './support/rpc';
import { shot } from './support/screens';

const POOL = 'e2e-relay-pool';
const SSH = 'gw.example.test:2222';
const WS = 'wss://gw.example.test/v1/ssh';
const ssh = { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '10.0.0.5', port: 22, login: 'root' };
const mysql = { '@type': 'type.googleapis.com/werbot.connector.mysql.v1.Config', host: 'db.invalid', username: 'svc' };

// the resource goes first: a pool with resources is not deleted
test.afterEach(async ({ page }) => {
	for (const name of ['e2e-relay-res', 'e2e-relay-mysql']) await removeNamed(page, 'ResourceService', 'Resource', 'resources', name);
	await removeNamed(page, 'GatewayService', 'Gateway', 'gateways', POOL);
});

// the JSON of a stored pool leaves out a false relay
const stored = async (page: Page) => {
	const pool = ((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === POOL);
	return { relay: false, relayUrl: '', ...pool };
};

async function openPool(page: Page) {
	await page.goto('/resources/gateways');
	await page.getByRole('button', { name: POOL, exact: true }).click();
	return page.getByRole('dialog', { name: POOL, exact: true });
}

// a drawer slides in: wait until it stands still, so a screenshot shows it whole
async function settled(drawer: Locator) {
	let last = -1;
	await expect
		.poll(async () => {
			const x = (await drawer.boundingBox())?.x ?? -2;
			const still = x === last;
			last = x;
			return still;
		})
		.toBe(true);
}

// the track of a switch is its only visible part: a click on its label toggles it
const flip = (page: Page, drawer: Locator) => drawer.getByRole('switch', { name: en.gateways_relay_label }).locator('xpath=ancestor::label').click();

test('relay switch keeps the addresses and the address form keeps the switch', async ({ page }) => {
	await loginAsOwner(page);
	await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: POOL });
	const drawer = await openPool(page);
	const relay = drawer.getByRole('switch', { name: en.gateways_relay_label });
	const relayUrl = drawer.getByText(/^ws:\/\/\S+\/v1\/ssh\/[0-9a-f-]{36}$/);
	await expect(drawer.getByText(en.gateways_relay_hint)).toContainText('leaves open ones alone');

	// a new pool has the relay on and shows its URL
	await expect(relay).toBeChecked();
	await expect(relayUrl).toBeVisible();
	await settled(drawer);
	await shot(page, 'sdd/stage44-relay-onboarding/screens/t11a-relay-on.png');

	// the addresses were saved elsewhere after this drawer loaded: the switch must not wipe them
	await rpc(page, 'werbot.v1.GatewayService/UpdateGateway', { id: (await stored(page)).id, sshAddress: SSH, wsUrl: WS });
	await drawer.getByLabel(en.gateways_ws_url_label).fill('wss://unsaved.example.test/v1/ssh'); // unsaved text stays out of the call too
	await flip(page, drawer);
	await expect(relay).not.toBeChecked();
	await expect(relayUrl).toHaveCount(0);
	await expect(page.getByText(en.common_saved).first()).toBeVisible();
	expect(await stored(page)).toMatchObject({ sshAddress: SSH, wsUrl: WS, relay: false });
	await shot(page, 'sdd/stage44-relay-onboarding/screens/t11a-relay-off.png');

	// closed and opened again at once, the switch shows the stored state, not the one of the first load
	await page.keyboard.press('Escape');
	await expect(drawer).toHaveCount(0);
	await page.getByRole('button', { name: POOL, exact: true }).click();
	await expect(relay).not.toBeChecked();
	await expect(relayUrl).toHaveCount(0);

	// saving the addresses leaves the switch alone
	await drawer.getByLabel(en.gateways_ssh_address_label).fill('gw2.example.test:2222');
	const updated = page.waitForResponse((r) => r.url().endsWith('/werbot.v1.GatewayService/UpdateGateway'));
	await drawer.locator('form', { has: page.getByLabel(en.gateways_ssh_address_label) }).getByRole('button', { name: en.gateways_ssh_address_save }).click();
	expect((await updated).ok()).toBe(true);
	await page.reload();
	await page.getByRole('button', { name: POOL, exact: true }).click();
	await expect(relay).not.toBeChecked();
	expect(await stored(page)).toMatchObject({ sshAddress: 'gw2.example.test:2222', relay: false });
	expect((await stored(page)).relayUrl).toBe('');

	// back on: the URL is there again, and the keyboard keeps the focus on the switch
	await relay.focus();
	await page.keyboard.press('Space');
	await expect(relay).toBeChecked();
	await expect(relayUrl).toBeVisible();
	await expect(relay).toBeFocused();
	expect(await stored(page)).toMatchObject({ relay: true });
});

test('the switch shows the stored state after a failed call and after a lost answer', async ({ page }) => {
	await loginAsOwner(page);
	await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: POOL });
	const drawer = await openPool(page);
	const relay = drawer.getByRole('switch', { name: en.gateways_relay_label });
	await expect(relay).toBeChecked();

	// the server refuses: toast, and the switch goes back to what is stored
	const unavailable = { status: 503, contentType: 'application/json', body: JSON.stringify({ code: 'unavailable', message: 'down' }) };
	const refuse = (r: Route) => r.fulfill(unavailable);
	await page.route('**/werbot.v1.GatewayService/UpdateGateway', refuse);
	await flip(page, drawer);
	await expect(page.getByText(en.error_unavailable)).toBeVisible();
	await expect(relay).toBeEnabled(); // the call is over, the list is read again
	await expect(relay).toBeChecked();
	expect((await stored(page)).relay).toBe(true);

	// the server stores the change, the answer is lost: the switch shows the stored state, off
	await page.unroute('**/werbot.v1.GatewayService/UpdateGateway', refuse);
	await page.route('**/werbot.v1.GatewayService/UpdateGateway', async (r) => {
		await r.fetch();
		await r.fulfill(unavailable);
	});
	await flip(page, drawer);
	await expect(relay).toBeEnabled(); // not while the call runs: that state is the wanted one
	await expect(relay).not.toBeChecked();
	expect((await stored(page)).relay).toBe(false);
});

test('the hint is no click target, and the focus stays where the user went during the call', async ({ page }) => {
	await loginAsOwner(page);
	await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: POOL });
	const drawer = await openPool(page);
	const relay = drawer.getByRole('switch', { name: en.gateways_relay_label });
	await expect(relay).toHaveAccessibleDescription(en.gateways_relay_hint);

	// a click on the explanation changes nothing and sends nothing
	const calls: string[] = [];
	page.on('request', (r) => r.url().endsWith('/werbot.v1.GatewayService/UpdateGateway') && calls.push(r.url()));
	await drawer.getByText(en.gateways_relay_hint).click();
	await expect(relay).toBeChecked();
	expect(calls).toEqual([]);

	// the call is slow: the user turns to the address field and types; the switch must not take the focus back
	await page.route('**/werbot.v1.GatewayService/UpdateGateway', async (r) => {
		await new Promise((done) => setTimeout(done, 1500));
		await r.continue();
	});
	const field = drawer.getByLabel(en.gateways_ssh_address_label);
	await relay.focus();
	await page.keyboard.press('Space');
	await field.focus();
	await page.keyboard.type('gw3.example.test:2222');
	await expect(relay).toBeEnabled();
	await expect(relay).not.toBeChecked();
	await expect(field).toBeFocused();
	await expect(field).toHaveValue('gw3.example.test:2222');
	expect(calls).toHaveLength(1);
});

test('a pool reachable only through the relay shows the client hints', async ({ page }) => {
	await loginAsOwner(page);
	const { gateway } = await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: POOL });
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', { name: 'e2e-relay-res', type: 'ssh', gatewayId: gateway.id, config: ssh });
	await page.goto(`/resources/${resource.id}`);
	await expect(page.locator('code', { hasText: /^werbot ssh e2e-relay-res$/ })).toBeVisible();
	await expect(page.getByText('<gateway-host>')).toHaveCount(0);

	// the hints that work after `werbot connect` stay: the pool has no SSH address and the relay is on
	const { resource: db } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', { name: 'e2e-relay-mysql', type: 'mysql', gatewayId: gateway.id, config: mysql });
	await page.goto(`/resources/${db.id}`);
	await expect(page.locator('code', { hasText: /^werbot connect e2e-relay-mysql$/ })).toBeVisible();
	await expect(page.locator('code', { hasText: 'mysql -h 127.0.0.1 -P 3306 --ssl-mode=DISABLED' })).toBeVisible();
	await expect(page.locator('code', { hasText: 'mariadb -h 127.0.0.1 -P 3306 --skip-ssl' })).toBeVisible();
	await expect(page.getByText('<gateway-host>')).toHaveCount(0);
	await page.goto(`/resources/${resource.id}`);

	// with an SSH address the plain ssh hint is right
	await rpc(page, 'werbot.v1.GatewayService/UpdateGateway', { id: gateway.id, sshAddress: SSH });
	await page.reload();
	await expect(page.locator('code', { hasText: /^ssh \S+\+e2e-relay-res@<gateway-host>$/ })).toBeVisible();
});

test('instance version badges and the banner of outdated gateways', async ({ page }) => {
	await loginAsOwner(page);
	const instance = (id: string, hostname: string, version: string, versionStatus: string) => ({ id, hostname, version, versionStatus, online: true, modules: [], connectors: [] });
	const body = toBinary(
		ListGatewaysResponseSchema,
		create(ListGatewaysResponseSchema, {
			gateways: [
				{
					id: '019a0000-0000-7000-8000-0000000000b1',
					name: 'e2e-old-pool',
					relay: true,
					instances: [instance('i1', 'e2e-ok', '1.5.0', 'ok'), instance('i2', 'e2e-soon', '1.3.2', 'deprecated'), instance('i3', 'e2e-refused', '1.0.1', 'unsupported'), instance('i4', 'e2e-blank', '', 'unsupported')]
				}
			]
		})
	);
	await page.route('**/werbot.v1.GatewayService/ListGateways', (r) => r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(body) }));
	await page.goto('/resources/gateways');

	const banner = page.getByRole('status').filter({ hasText: en.gateways_version_title });
	await expect(banner).toBeVisible();
	await expect(banner.getByText(en.gateways_version_refused_text)).toBeVisible();
	await expect(banner.getByText(en.gateways_version_deprecated_text)).toBeVisible();
	// each group lists its gateways, the version they last reported and the unknown one
	const lines = banner.getByRole('list');
	await expect(lines.first().getByRole('listitem')).toHaveText(['e2e-refused in pool e2e-old-pool, version 1.0.1', 'e2e-blank in pool e2e-old-pool, version unknown']);
	await expect(lines.last().getByRole('listitem')).toHaveText(['e2e-soon in pool e2e-old-pool, version 1.3.2']);
	await expect(banner).not.toContainText('e2e-ok');
	const docs = banner.getByRole('link', { name: en.gateways_version_docs });
	await expect(docs).toHaveAttribute('href', 'https://docs.werbot.com/gateway/#versions');
	await expect(docs).toHaveAttribute('target', '_blank');
	await shot(page, 'sdd/stage44-relay-onboarding/screens/t11a-versions-banner.png');

	await page.getByRole('button', { name: 'e2e-old-pool', exact: true }).click();
	const drawer = page.getByRole('dialog', { name: 'e2e-old-pool', exact: true });
	const row = (host: string) => drawer.getByRole('row', { name: new RegExp(host) });
	await expect(row('e2e-ok').getByText(en.gateways_version_refused)).toHaveCount(0);
	await expect(row('e2e-ok').getByText(en.gateways_version_deprecated)).toHaveCount(0);
	await expect(row('e2e-soon').getByText(en.gateways_version_deprecated, { exact: true })).toBeVisible();
	await expect(row('e2e-refused').getByText(en.gateways_version_refused, { exact: true })).toBeVisible();
	await settled(drawer);
	await shot(page, 'sdd/stage44-relay-onboarding/screens/t11a-versions-badges.png');
});

test('no banner while every gateway is current', async ({ page }) => {
	await loginAsOwner(page);
	await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: POOL });
	await page.goto('/resources/gateways');
	await expect(page.getByRole('button', { name: POOL, exact: true })).toBeVisible();
	await expect(page.getByText(en.gateways_version_title)).toHaveCount(0);
});
