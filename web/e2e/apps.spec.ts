import { execFileSync } from 'node:child_process';
import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { choose } from './support/select';
import { loginAsOwner } from './support/auth';
import { openNew } from './support/resources';
import { removeNamed, rpc } from './support/rpc';
import { shot } from './support/screens';

const POOL = 'e2e-apps-pool';
const APP = 'e2e-grafana';

// a failed step leaves the pool and the resource behind
test.afterEach(async ({ page }) => {
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', APP);
	await removeNamed(page, 'GatewayService', 'Gateway', 'gateways', POOL);
});

// a fresh *.apps.e2e.test pair; no private key is kept in the repository
function appsCert(): { cert: string; key: string } {
	return JSON.parse(execFileSync('go', ['run', './internal/e2e/appscert'], { cwd: '..', encoding: 'utf8' }));
}

async function createPool(page: Page) {
	await page.getByRole('button', { name: en.gateways_create }).click();
	const modal = page.getByRole('dialog', { name: en.gateways_create });
	await modal.getByLabel(en.gateways_name_label).fill(POOL);
	await modal.getByRole('button', { name: en.gateways_create }).click();
	await expect(modal).toHaveCount(0);
}

test('apps domain card, site form and open page', async ({ page }) => {
	test.setTimeout(120_000);
	await loginAsOwner(page);

	// the pool's apps domain with its wildcard certificate: saved, the expiry shows, the key is never shown again
	await page.goto('/gateways');
	await createPool(page);
	await page.getByRole('row', { name: new RegExp(`^${POOL}\\s`) }).getByRole('cell').nth(1).click();
	const drawer = page.getByRole('dialog', { name: POOL, exact: true });
	await expect(drawer.getByRole('heading', { name: en.gateways_apps_title })).toBeVisible();
	const { cert, key } = appsCert();
	await drawer.getByLabel(en.gateways_apps_domain).fill('apps.e2e.test');
	await drawer.getByLabel(en.gateways_apps_cert).fill(cert);
	await drawer.getByLabel(en.gateways_apps_key).fill(key);
	const card = drawer.getByRole('region', { name: en.gateways_apps_title });
	await card.getByRole('button', { name: en.gateways_apps_save, exact: true }).click();
	await expect(drawer.getByText(en.gateways_apps_not_after.split('{')[0].trim())).toBeVisible();
	await expect(drawer.getByLabel(en.gateways_apps_key)).toHaveValue('');
	await shot(page, 'screens/apps/pool-apps-domain.png');
	await page.keyboard.press('Escape');

	// a site resource: upstream, then a basic credential whose value is never shown
	await openNew(page, 'site', en.resources_category_applications);
	await page.getByLabel(en.resources_name).fill(APP);
	await page.getByLabel(en.resources_site_upstream).fill('https://grafana.e2e.test');
	await choose(page.getByLabel(en.resources_gateway_label), POOL);
	await shot(page, 'screens/apps/site-form.png');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/([0-9a-f-]{36})$/);
	const id = page.url().split('/').pop()!;

	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await page.getByLabel(en.cred_username).fill('app');
	await page.getByLabel(en.cred_kind_password, { exact: true }).fill('e2e-site-password');
	await page.getByRole('button', { name: en.cred_save }).first().click();
	await expect(page.getByText(en.cred_set_basic)).toBeVisible();
	await expect(page.getByLabel(en.cred_kind_password, { exact: true })).toHaveValue('');
	await shot(page, 'screens/apps/site-credential.png');

	// the owner may open the application only with an access binding to it
	const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
	await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: id });

	// the login redirect of an application lands here: the open page sends the browser to the application's callback
	const callback = page.waitForRequest((r) => new RegExp(`^https://${APP}\\.apps\\.e2e\\.test/\\.werbot/callback\\?code=`).test(r.url()));
	await page.goto(`/apps/${id}/open?state=${'a'.repeat(43)}&next=%2F`).catch(() => undefined); // the navigation to the test domain fails
	expect((await callback).url()).toContain('code=');
});
