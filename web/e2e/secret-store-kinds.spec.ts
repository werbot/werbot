import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { removeNamed, rpc } from './support/rpc';
import { choose } from './support/select';

// the e2e server's public URL (playwright.config.ts): the issuer of workload JWTs
const issuer = 'http://localhost:18080';

test.beforeEach(async ({ page }) => {
	await loginAsOwner(page);
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', 'e2e-kinds-ref');
});

test.afterEach(async ({ page }) => removeNamed(page, 'ResourceService', 'Resource', 'resources', 'e2e-kinds-ref'));

test('core shows only vault without overlay', async ({ page }) => {
	// the panel loads the identity (and creates the CA on first use) only on Show
	let identityCalls = 0;
	page.on('request', (r) => void (r.url().endsWith('/SecretStoreService/GetWorkloadIdentity') && identityCalls++));
	await page.goto('/resources/secret-stores');
	await page.getByRole('button', { name: en.secretstores_create }).first().click();
	const drawer = page.getByRole('dialog', { name: en.secretstores_create });
	// without the edition overlay no other kind has a form: Vault is the only choice
	await drawer.getByLabel(en.secretstores_kind, { exact: true }).click();
	await expect(page.getByRole('menuitem')).toHaveText([en.secretstores_kind_vault]);
	await page.keyboard.press('Escape');
	await expect(drawer.getByLabel(en.secretstores_namespace)).toBeVisible();
	await drawer.getByRole('button', { name: en.common_cancel }).click();

	// the workload identity: the server signs JWTs here, so issuer and JWKS URL show with the CA
	const panel = page.locator('section', { hasText: en.secretstores_workload_title });
	const show = panel.getByRole('button', { name: en.secretstores_workload_show });
	await expect(show).toBeVisible();
	await expect(panel.locator('pre')).toHaveCount(0);
	expect(identityCalls).toBe(0);
	await show.click();
	await expect(panel.getByText(issuer, { exact: true })).toBeVisible();
	await expect(panel.getByText(`${issuer}/oauth/keys`, { exact: true })).toBeVisible();
	await expect(panel.locator('pre')).toHaveText(/^-----BEGIN CERTIFICATE-----/);
	await expect(panel.getByText(en.secretstores_workload_no_jwt)).toHaveCount(0);
	const identity = await rpc(page, 'werbot.v1.SecretStoreService/GetWorkloadIdentity', {});
	await expect(panel.locator('pre')).toHaveText(identity.caPem.trim());
});

test('a reference takes only the schemes of the store kinds', async ({ page }) => {
	// the embedded gateway registers its "local" pool shortly after the server starts
	const local = async () => ((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(local, { timeout: 30_000 }).toBeTruthy();
	const pool = (await local()).id;
	const res = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: 'e2e-kinds-ref',
		type: 'ssh',
		gatewayId: pool,
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' }
	});
	await page.goto(`/resources/${res.resource.id}`);
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await page.getByRole('tab', { name: en.resources_credential_mode_ref }).first().click();
	await expect(page.getByText(en.secretstores_ref_schemes.replace('{schemes}', 'vault://'))).toBeVisible();
	const field = page.getByLabel(en.resources_credential_ref, { exact: true });
	// a scheme no store kind has is refused before any request
	const mismatch = () => field.evaluate((e: HTMLInputElement) => e.validity.patternMismatch);
	await field.fill('aws://main/db#password');
	expect(await mismatch()).toBe(true);
	await field.fill('vault://main/kv/app#password');
	expect(await mismatch()).toBe(false);
});

test('the vault drawer fits without scrolling', async ({ page }) => {
	// the owner UI rule: no modal scroll, at a laptop viewport 846 px tall
	await page.setViewportSize({ width: 1280, height: 846 });
	await page.goto('/resources/secret-stores');
	await page.getByRole('button', { name: en.secretstores_create }).first().click();
	const drawer = page.getByRole('dialog', { name: en.secretstores_create });
	const fits = () => page.locator('.miso-drawer__body').evaluate((el) => el.scrollHeight <= el.clientHeight);
	for (const method of [en.secretstores_auth_jwt, en.secretstores_auth_kubernetes, en.secretstores_auth_approle, en.secretstores_auth_token]) {
		await choose(drawer.getByLabel(en.secretstores_auth_method), method);
		await expect.poll(fits, { message: `${method}: the drawer body does not scroll` }).toBe(true);
	}
});
