import { create, fromBinary, toBinary, type DescMessage, type MessageInitShape } from '@bufbuild/protobuf';
import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { CreateGatewayResponseSchema, ListGatewaysResponseSchema } from '../src/lib/gen/werbot/v1/gateway_pb';
import { ListResourcesResponseSchema } from '../src/lib/gen/werbot/v1/resource_pb';
import { GetFeaturesResponseSchema, GetVersionResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import { loginAsOwner } from './support/auth';
import { removeNamed, rpc } from './support/rpc';
import { shot as save } from './support/screens';

const POOL = 'e2e-wizard-pool';
const SHOTS = 'sdd/stage44-relay-onboarding/screens/t11b';
const OTHER_POOL = '019a0000-0000-7000-8000-0000000000d1';

// a failed step leaves its pool behind, and the resource specs count on a single pool; the host token of the wizard is revoked too
test.afterEach(async ({ page }) => {
	await removeNamed(page, 'GatewayService', 'Gateway', 'gateways', POOL);
	const { tokens = [] }: { tokens?: { id: string; name: string }[] } = await rpc(page, 'werbot.v1.HostService/ListJoinTokens', {});
	for (const t of tokens.filter((t) => t.name === `${POOL}-host`)) await rpc(page, 'werbot.v1.HostService/RevokeJoinToken', { id: t.id });
});

// screens keep no token: every command is boxed out
const shot = (page: Page, name: string) => save(page, `${SHOTS}-${name}.png`, [page.locator('code')]);
const proto = <S extends DescMessage>(schema: S, init: MessageInitShape<S>) => ({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(schema, create(schema, init))) });

async function fillWizard(page: Page, host: boolean) {
	await page.goto('/resources/gateways/new');
	await page.getByLabel(en.gateways_name_label).fill(POOL);
	if (host) await page.getByText(en.gateways_new_host).click();
	await page.getByRole('button', { name: en.gateways_new_create }).click();
}

const linux = (page: Page) => page.locator('code', { hasText: /\| sudo sh -s -- --token wjt_/ });
const connected = (page: Page) => page.getByText('Gateway connected: e2e-host (1.5.0)');
const stored = async (page: Page) => (await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways.find((g: { name: string }) => g.name === POOL);

// ListGateways answers for the new pool: the real list until `online()` is true, then an online instance
async function connectWhen(page: Page, online: () => boolean) {
	const id = (await stored(page)).id;
	const body = proto(ListGatewaysResponseSchema, { gateways: [{ id, name: POOL, online: true, instances: [{ hostname: 'e2e-host', version: '1.5.0', online: true }] }] });
	const calls = { n: 0 };
	await page.route('**/werbot.v1.GatewayService/ListGateways', (r) => {
		calls.n++;
		return online() ? r.fulfill(body) : r.continue();
	});
	return calls;
}

// the wizard polls the list every 3 s: the first answer is the real one (no instance), the later ones show an online instance
function connectFromSecondPoll(page: Page) {
	let n = 0;
	return connectWhen(page, () => ++n > 1);
}

test('wizard creates pool and shows install command', async ({ page }) => {
	await loginAsOwner(page);
	await page.goto('/resources/gateways');
	await page.getByRole('button', { name: en.gateways_new_title }).click();
	await expect(page).toHaveURL(/\/resources\/gateways\/new$/);
	await shot(page, '1-form');
	await fillWizard(page, true);

	// the keyboard focus moves to the install card, and its tabs are named
	await expect(page.getByRole('region', { name: en.gateways_new_install })).toBeFocused();
	// one-hour token for one gateway; the Linux command carries the host token too
	await expect(linux(page)).toHaveText(/\| sudo sh -s -- --token wjt_\S+ --with-host wht_\S+$/);
	const token = (await linux(page).textContent())?.match(/wjt_\S+/)?.[0] ?? '';
	await expect(page.getByRole('tabpanel', { name: en.gateways_new_tab_linux })).toBeVisible();
	await expect(page.getByText(/valid for one hour and for one gateway/)).toBeVisible();
	// the tokens live in the page only
	expect(page.url()).not.toContain('wjt_');
	expect(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))).not.toMatch(/wjt_|wht_/);
	await expect(page.getByText(en.gateways_new_waiting)).toBeVisible();
	await shot(page, '2-linux');

	// the address in the commands is the one of the relay URL of the pool (WERBOT_WEB_URL)
	const relay = new URL((await stored(page)).relayUrl);
	const server = `http://${relay.host}`;
	await expect(linux(page)).toContainText(`curl -fsSL ${server}/install.sh`);
	await page.getByRole('tab', { name: en.gateways_new_tab_docker }).click();
	await expect(page.getByRole('tab', { name: en.gateways_new_tab_docker })).toHaveAttribute('aria-selected', 'true');
	await expect(page.locator('code', { hasText: /^docker run / })).toHaveText(
		new RegExp(`-e WERBOT_GATEWAY_SERVER_URL=${server} -e WERBOT_GATEWAY_JOIN_TOKEN=${token} ghcr\\.io/werbot/werbot:\\S+ gateway$`)
	);
	// an http:// server cannot be reached from a container
	await expect(page.getByText(en.gateways_new_http_note)).toBeVisible();
	await expect(page.getByText(en.gateways_new_docker_retry)).toBeVisible();
	await shot(page, '3-docker');
	await page.getByRole('tab', { name: en.gateways_new_tab_kubernetes }).click();
	await expect(page.getByRole('tab', { name: en.gateways_new_tab_kubernetes })).toHaveAttribute('aria-selected', 'true');
	await expect(page.locator('code', { hasText: /^helm install / })).toHaveText(
		new RegExp(`^helm install werbot-gateway oci://ghcr\\.io/werbot/charts/werbot-gateway .*--set serverURL=${server} --set joinToken=${token}`)
	);
	await expect(page.getByText(en.gateways_new_http_note)).toBeVisible();
	await shot(page, '4-kubernetes');

	// the form keeps what was typed, and Done leads to the list with the new pool
	await expect(page.getByLabel(en.gateways_name_label)).toHaveValue(POOL);
	await page.getByRole('button', { name: en.gateways_new_done }).click();
	await expect(page).toHaveURL(/\/resources\/gateways$/);
	await expect(page.getByRole('button', { name: POOL, exact: true })).toBeVisible();
});

test('plain-http server shows no Linux command', async ({ page }) => {
	await loginAsOwner(page);
	// the real pool, as a server with WERBOT_WEB_URL=http://ui.example.test returns it
	await page.route('**/werbot.v1.GatewayService/CreateGateway', async (r) => {
		const res = fromBinary(CreateGatewayResponseSchema, await (await r.fetch()).body());
		if (res.gateway) res.gateway.relayUrl = `ws://ui.example.test/v1/ssh/${res.gateway.id}`;
		await r.fulfill(proto(CreateGatewayResponseSchema, res));
	});
	await fillWizard(page, true);

	await expect(page.getByRole('tab', { name: en.gateways_new_tab_linux })).toHaveAttribute('aria-selected', 'true');
	await expect(page.getByText(en.gateways_new_linux_http)).toBeVisible();
	await expect(page.locator('code')).toHaveCount(0);
	await shot(page, '11-plain-http');
	// the token is there: Docker names the same server, with its own note
	await page.getByRole('tab', { name: en.gateways_new_tab_docker }).click();
	await expect(page.locator('code', { hasText: /^docker run / })).toContainText('-e WERBOT_GATEWAY_SERVER_URL=http://ui.example.test -e WERBOT_GATEWAY_JOIN_TOKEN=wjt_');
	await expect(page.getByText(en.gateways_new_http_note)).toBeVisible();
});

test('wizard waits for gateway', async ({ page }) => {
	test.setTimeout(60_000);
	await loginAsOwner(page);
	await fillWizard(page, false);
	// without the host option the command has no host token
	await expect(linux(page)).toHaveText(/\| sudo sh -s -- --token wjt_\S+$/);
	await expect(page.getByText(en.gateways_new_waiting)).toBeVisible();
	await connectFromSecondPoll(page);

	await expect(connected(page)).toBeVisible({ timeout: 20_000 });
	await expect(page.getByRole('button', { name: en.gateways_new_add_resource })).toBeVisible();
	await shot(page, '5-connected');
});

test('wizard waits for the host resource created with the new pool', async ({ page }) => {
	test.setTimeout(60_000);
	await loginAsOwner(page);
	await fillWizard(page, true);
	await expect(linux(page)).toHaveText(/--with-host wht_\S+$/);
	await connectFromSecondPoll(page);
	// the resource is found by the pool and its age: a resource of another pool, and one the pool took over (the first pool of an
	// organization takes every resource without a pool, so these are older than the pool), do not count
	const pool = await stored(page);
	const created = Date.parse(pool.createdAt) / 1000;
	const resource = (name: string, gatewayId: string, seconds: number) => ({ id: '019a0000-0000-7000-8000-0000000000c1', name, gatewayId, createdAt: { seconds: BigInt(Math.floor(seconds)) } });
	const others = [resource('other', OTHER_POOL, created + 5), resource('old-db', pool.id, created - 3600)];
	let calls = 0;
	await page.route('**/werbot.v1.ResourceService/ListResources', (r) =>
		r.fulfill(proto(ListResourcesResponseSchema, { resources: ++calls < 3 ? others : [...others, resource('e2e-host', pool.id, created + 1)] }))
	);

	await expect(connected(page)).toBeVisible({ timeout: 20_000 });
	await expect(page.getByText(en.gateways_new_host_waiting)).toBeVisible();
	await expect(page.getByText('Host registered: e2e-host')).toBeVisible({ timeout: 20_000 });
	await expect(page.getByText('Host registered: old-db')).toHaveCount(0);
	await expect(page.locator('code', { hasText: /^werbot ssh e2e-host$/ })).toBeVisible();
	await page.getByRole('region', { name: en.gateways_new_install }).scrollIntoViewIfNeeded();
	await shot(page, '6-host');
	await page.getByRole('button', { name: en.gateways_new_open_terminal }).click();
	await expect(page).toHaveURL(/\/terminal\/e2e-host$/);
});

test('a token that failed or expired is replaced by a new one', async ({ page }) => {
	await loginAsOwner(page);
	await page.clock.install();
	// the pool is created, the token is not: the page says so and offers a new one
	await page.route('**/werbot.v1.GatewayService/CreateJoinToken', (r) => r.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ code: 'unavailable', message: 'down' }) }), { times: 1 });
	await fillWizard(page, false);
	await expect(page.getByText(en.error_unavailable)).toBeVisible();
	await expect(page.getByText(en.gateways_new_token_none)).toBeVisible();
	await shot(page, '7-no-token');
	await page.getByRole('button', { name: en.gateways_new_token_new }).click();
	await expect(linux(page)).toBeVisible();
	const first = (await linux(page).textContent())?.match(/wjt_\S+/)?.[0];

	// an hour later the token is expired and the command is gone
	await page.clock.fastForward('01:01:00');
	await expect(page.getByText(en.gateways_new_token_expired)).toBeVisible();
	await expect(linux(page)).toHaveCount(0);
	await shot(page, '8-expired');
	await page.clock.setSystemTime(new Date()); // the server's clock did not move: its new token is valid for an hour from now
	await page.getByRole('button', { name: en.gateways_new_token_new }).click();
	await expect(linux(page)).toBeVisible();
	expect((await linux(page).textContent())?.match(/wjt_\S+/)?.[0]).not.toBe(first);
});

test('a gateway that enrolls as the token runs out is seen, and one that is connected stays shown after the hour', async ({ page }) => {
	await loginAsOwner(page);
	await page.clock.install();
	await fillWizard(page, false);
	await expect(linux(page)).toBeVisible();
	let online = false;
	const calls = await connectWhen(page, () => online);

	// the hour is over and nobody came: the notice shows, the page still listens
	await page.clock.fastForward('01:00:30');
	await expect(page.getByText(en.gateways_new_token_expired)).toBeVisible();
	online = true;
	await page.clock.runFor('00:04');
	await expect(connected(page)).toBeVisible();
	// connected: no expiry notice, and the status stays when the hour of the page is long over
	await expect(page.getByText(en.gateways_new_token_expired)).toHaveCount(0);
	await expect(page.getByRole('button', { name: en.gateways_new_token_new })).toHaveCount(0);
	await page.clock.fastForward('02:00:00');
	await expect(connected(page)).toBeVisible();
	await expect(page.getByText(en.gateways_new_token_expired)).toHaveCount(0);
	expect(calls.n).toBeGreaterThan(0);
});

test('the page stops listening a while after the token ran out', async ({ page }) => {
	await loginAsOwner(page);
	await page.clock.install();
	await fillWizard(page, false);
	await expect(linux(page)).toBeVisible();
	const calls = await connectWhen(page, () => false);
	await page.clock.fastForward('01:05:00');
	await expect(page.getByText(en.gateways_new_token_expired)).toBeVisible();
	await page.evaluate(() => Promise.resolve()); // the timer of the poll ends in the next update
	const before = calls.n;
	await page.clock.runFor('00:15');
	expect(calls.n).toBe(before);
});

test('on an Enterprise server the commands use the Enterprise image and Linux says what its packages hold', async ({ page }) => {
	await loginAsOwner(page);
	await page.route('**/werbot.v1.SystemService/GetFeatures', (r) => r.fulfill(proto(GetFeaturesResponseSchema, { edition: 'enterprise', status: 'valid' })));
	await page.route('**/werbot.v1.SystemService/GetVersion', (r) => r.fulfill(proto(GetVersionResponseSchema, { version: '1.5.0' })));
	await fillWizard(page, false);

	// Docker comes first: the packages hold the Community gateway; the Linux tab stays, with its note
	await expect(page.getByRole('tab', { name: en.gateways_new_tab_docker })).toHaveAttribute('aria-selected', 'true');
	await expect(page.locator('code', { hasText: /^docker run / })).toHaveText(/ ghcr\.io\/werbot\/werbot-ee:v1\.5\.0 gateway$/);
	await page.getByRole('tab', { name: en.gateways_new_tab_kubernetes }).click();
	const helm = page.locator('code', { hasText: /^helm install / });
	await expect(helm).toHaveText(/--set image\.repository=ghcr\.io\/werbot\/werbot-ee --set image\.tag=v1\.5\.0$/);
	await expect(helm).not.toContainText('--version');
	await page.getByRole('tab', { name: en.gateways_new_tab_linux }).click();
	const note = page.getByRole('status').filter({ hasText: en.gateways_new_ee_title });
	await expect(note).toContainText(en.gateways_new_ee_note);
	await expect(linux(page)).toBeVisible();
	await shot(page, '9-enterprise-linux');
	await note.getByRole('button', { name: en.gateways_new_tab_docker }).click();
	await expect(page.getByRole('tab', { name: en.gateways_new_tab_docker })).toHaveAttribute('aria-selected', 'true');
});

test('Enterprise with the host option opens on Linux; a development Enterprise build has no image to name', async ({ page }) => {
	await loginAsOwner(page);
	await page.route('**/werbot.v1.SystemService/GetFeatures', (r) => r.fulfill(proto(GetFeaturesResponseSchema, { edition: 'enterprise', status: 'valid' })));
	await fillWizard(page, true);
	await expect(page.getByRole('tab', { name: en.gateways_new_tab_linux })).toHaveAttribute('aria-selected', 'true');
	await expect(linux(page)).toHaveText(/--with-host wht_/);
	// the e2e server is a development build
	await page.getByRole('tab', { name: en.gateways_new_tab_docker }).click();
	await expect(page.getByText(en.gateways_new_ee_dev.replace('{version}', 'dev'))).toBeVisible();
	await expect(page.locator('code', { hasText: /^docker run / })).toHaveCount(0);
	await page.getByRole('tab', { name: en.gateways_new_tab_kubernetes }).click();
	await expect(page.getByText(en.gateways_new_ee_dev.replace('{version}', 'dev'))).toBeVisible();
	await shot(page, '10-enterprise-dev');
});

test('when the version or the edition did not load, Docker and Kubernetes say so and Linux still works', async ({ page }) => {
	await loginAsOwner(page);
	await page.route('**/werbot.v1.SystemService/GetVersion', (r) => r.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ code: 'unavailable', message: 'down' }) }));
	await fillWizard(page, false);
	await expect(linux(page)).toBeVisible();
	for (const tab of [en.gateways_new_tab_docker, en.gateways_new_tab_kubernetes]) {
		await page.getByRole('tab', { name: tab }).click();
		await expect(page.getByText(en.gateways_new_info_failed)).toBeVisible();
	}
	await expect(page.locator('code', { hasText: /^(docker run|helm install) / })).toHaveCount(0);
});
