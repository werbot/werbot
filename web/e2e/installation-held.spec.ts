import { create, fromBinary, toBinary, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { expect, test, type Page } from '@playwright/test';
import { ListGrantsResponseSchema, RevokeGrantResponseSchema } from '../src/lib/gen/werbot/v1/access_request_pb';
import { GetFeaturesResponseSchema, OutboundSchema } from '../src/lib/gen/werbot/v1/system_pb';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext, OWNER } from './support/auth';
import { fits } from './support/dialog';
import { answer, rpc } from './support/rpc';
import { shot } from './support/screens';

const PHONE = { width: 360, height: 1200 };
const screen = (page: Page, name: string) => shot(page, `sdd/installation-copy/task-4-screens/${name}.png`);
const banner = (page: Page) => page.locator('.banners .miso-banner').filter({ hasText: en.banner_held });
const hours = (n: number) => timestampFromDate(new Date(Date.now() + n * 3_600_000));
type Outbound = MessageInitShape<typeof OutboundSchema>;

// the server of these tests acts: only what it says about that is replaced, by what init returns at the time
async function says(page: Page, init: () => Outbound) {
	await page.route('**/werbot.v1.SystemService/GetFeatures', async (r) => {
		const res = await r.fetch();
		const features = fromBinary(GetFeaturesResponseSchema, await res.body());
		features.outbound = create(OutboundSchema, init());
		await r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(GetFeaturesResponseSchema, features)) });
	});
}

// nothing on the page is wider than the screen of a phone
async function fitsPhone(page: Page) {
	await page.setViewportSize(PHONE);
	const wide = await page.locator('main').evaluate((el) => el.scrollWidth - el.clientWidth);
	expect(wide).toBeLessThanOrEqual(0);
}

test('a member sees that Werbot waits, and the banner goes by itself', async ({ page }) => {
	let stopped = true;
	await page.clock.install();
	await says(page, () => ({ stopped }));
	await page.goto('/login');
	await loginWithNext(page, BOB);
	await expect(banner(page)).toHaveText(en.banner_held);
	await expect(banner(page).getByRole('button')).toHaveCount(0);
	await screen(page, 'banner-member');
	await fitsPhone(page);
	await screen(page, 'banner-member-360');
	stopped = false;
	await page.clock.runFor(61_000);
	await expect(banner(page)).toHaveCount(0);
});

test('an admin of the organization also sees what is with the gateways', async ({ page }) => {
	let gateways: Outbound['gateways'] = { until: hours(7.7), expired: 0n };
	await says(page, () => ({ stopped: true, gateways }));
	await loginAsOwner(page);
	await expect(banner(page)).toContainText(en.banner_held_revoked);
	await expect(banner(page)).toContainText(/If this lasts longer than 7h 4\dm, gateways/);
	await expect(banner(page)).toContainText(en.gateways_held_lost);
	await screen(page, 'banner-admin');
	await fitsPhone(page);
	await screen(page, 'banner-admin-360');
	gateways = { until: hours(7.7), hostChanged: true };
	await page.reload();
	await expect(banner(page)).toContainText(en.gateways_held_host);
	await expect(banner(page)).not.toContainText(en.gateways_held_lost);
});

test('the card says why the installation is stopped and what to do', async ({ page }) => {
	const wide = page.viewportSize()!;
	const command = `werbot-server installation confirm --by ${OWNER.email}`;
	const at = { address: 'werbot.example.test:8443', stoppedSince: hours(-2), gateways: { until: hours(7.7), expired: 2n } };
	let now: Outbound = {};
	await says(page, () => now);
	await loginAsOwner(page);
	const card = page.locator('.miso-settings-card').filter({ hasText: en.instance_held_title }).first();
	for (const [name, init, texts, confirm] of [
		['changed', { ...at, reason: 'changed', unconfirmed: true, changed: ['cluster', 'address'], confirmedAddress: 'werbot.example.test' },
			[en.instance_held_reason_changed, 'werbot.example.test:8443', en.instance_held_address_before, en.instance_held_mark_cluster, en.instance_held_expired.replace('{count}', '2')], true],
		['never-confirmed', { ...at, reason: 'never_confirmed', unconfirmed: true }, [en.instance_held_reason_never], true],
		['switched-off', { ...at, reason: 'switched_off' }, [en.instance_held_reason_off], false],
		['switched-off-unconfirmed', { ...at, reason: 'switched_off', unconfirmed: true, clusterUnchecked: true }, [en.instance_held_reason_off_unconfirmed, en.instance_held_cluster], true]
	] as const) {
		now = { stopped: true, installation: { ...init, changed: 'changed' in init ? [...init.changed] : [] } };
		await page.setViewportSize(wide);
		await page.goto('/instance/settings');
		await expect(card.getByText(en.instance_held_stopped, { exact: true })).toBeVisible();
		for (const text of [...texts, en.instance_held_restored]) await expect(card).toContainText(text);
		await expect(card.getByText(command, { exact: true })).toHaveCount(confirm ? 1 : 0);
		await expect(card.getByText(en.instance_held_changed, { exact: true })).toHaveCount(name === 'changed' ? 1 : 0);
		await screen(page, `card-${name}`);
		await fitsPhone(page);
		await screen(page, `card-${name}-360`);
	}
	now = { installation: { address: 'werbot.example.test', clusterUnchecked: true } };
	await page.setViewportSize(wide);
	await page.goto('/instance/settings');
	await expect(card.getByText(en.instance_held_running, { exact: true })).toBeVisible();
	await expect(card).toContainText(en.instance_held_cluster);
	await expect(card).not.toContainText(en.instance_held_restored);
	await expect(card.getByText(en.instance_held_since, { exact: true })).toHaveCount(0);
	await expect(banner(page)).toHaveCount(0);
	await screen(page, 'card-running');
});

test('a change that the gateways do not have shows a warning in the place of its message', async ({ page }) => {
	let stopped = true;
	await says(page, () => ({ stopped }));
	await loginAsOwner(page);
	const toasts = page.locator('.miso-toast');
	await answer(page, '**/werbot.v1.AccessRequestService/ListGrants', ListGrantsResponseSchema, () => ({
		grants: [{ id: '019b0000-0000-7000-8000-000000000001', userLogin: 'bob', resourceName: 'db-1', expiresAt: hours(1) }]
	}));
	await page.route('**/werbot.v1.AccessRequestService/RevokeGrant', (r) =>
		r.fulfill({ status: 200, contentType: 'application/proto', headers: { 'Werbot-Not-Delivered': 'gateways' }, body: Buffer.from(toBinary(RevokeGrantResponseSchema, create(RevokeGrantResponseSchema))) })
	);
	await page.goto('/activity/requests?tab=grants');
	await page.getByRole('button', { name: en.common_more, exact: true }).click();
	await page.getByRole('menuitem', { name: en.requests_grant_revoke }).click();
	const dialog = await fits(page, en.requests_grant_revoke);
	await expect(dialog).toContainText(en.requests_grant_revoke_confirm_held);
	await expect(dialog).not.toContainText('at once');
	await screen(page, 'revoke-dialog');
	await dialog.getByRole('button', { name: en.requests_grant_revoke, exact: true }).click();
	await expect(toasts).toHaveCount(1);
	await expect(toasts).toContainText(en.toast_undelivered);
	await expect(dialog).toHaveCount(0);
	await screen(page, 'revoke-warning');

	// the page of a resource loads its bindings again before its message
	const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
	const { gateways } = await rpc(page, 'werbot.v1.GatewayService/ListGateways', {});
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: 'e2e-held',
		type: 'ssh',
		gatewayId: gateways[0].id,
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'root' }
	});
	await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: resource.id });
	await page.route('**/werbot.v1.AccessService/DeleteBinding', async (r) => {
		const response = await r.fetch();
		await r.fulfill({ response, headers: { ...response.headers(), 'werbot-not-delivered': 'gateways' } });
	});
	stopped = false;
	await page.goto(`/resources/${resource.id}?tab=access`);
	await page.getByRole('button', { name: en.common_more, exact: true }).click();
	await page.getByRole('menuitem').first().click();
	await expect(banner(page)).toHaveCount(0);
	stopped = true; // the server restarted into the stop, and the page is from before
	await page.getByRole('dialog').getByRole('button').last().click();
	await expect(banner(page)).toBeVisible();
	await expect(page.getByText(en.access_none)).toBeVisible();
	await expect(toasts).toHaveCount(1);
	await expect(toasts).toContainText(en.toast_undelivered);
	await rpc(page, 'werbot.v1.ResourceService/DeleteResource', { id: resource.id });
});
