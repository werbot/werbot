import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { removeNamed, rpc } from './support/rpc';
import { choose } from './support/select';

const svc = 'werbot.v1.SecretStoreService/';
// a write-only test value: it must never come back into the page
const token = 'e2e-vault-token-not-shown';

// the embedded gateway registers its "local" pool shortly after the server starts
async function localPool(page: Page): Promise<string> {
	const pool = async () => ((await rpc(page, 'werbot.v1.GatewayService/ListGateways', {})).gateways ?? []).find((g: { name: string }) => g.name === 'local');
	await expect.poll(pool, { timeout: 30_000 }).toBeTruthy();
	return (await pool()).id;
}

const sshConfig = { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '127.0.0.1', port: 2022, login: 'e2e' };
// a postgres resource with an agent login: its credentials tab shows the agent_readonly slot
const pgConfig = { '@type': 'type.googleapis.com/werbot.connector.postgres.v1.Config', host: 'db.invalid', database: 'app', username: 'svc', sslmode: 'disable', agentUsername: 'werbot_agent' };

// a jwt store offered to the local pool and a resource on that pool
async function storeAndResource(page: Page, store: string, resource: string, type = 'ssh', config: object = sshConfig) {
	const pool = await localPool(page);
	await rpc(page, svc + 'CreateSecretStore', { name: store, address: 'https://vault.example.com:8200', authMethod: 'jwt', authConfig: { role: 'gw' }, poolIds: [pool] });
	const res = await rpc(page, 'werbot.v1.ResourceService/CreateResource', { name: resource, type, gatewayId: pool, config });
	return res.resource.id as string;
}

// the cleanup a failed step would skip: resources first, their refs go with them
async function cleanup(page: Page) {
	for (const name of ['e2e-vault-ref', 'e2e-vault-agent']) await removeNamed(page, 'ResourceService', 'Resource', 'resources', name);
	for (const name of ['e2e-token', 'e2e-ref']) await removeNamed(page, 'SecretStoreService', 'SecretStore', 'stores', name);
}

test.beforeEach(async ({ page }) => {
	await loginAsOwner(page);
	await cleanup(page);
});

test.afterEach(async ({ page }) => cleanup(page));

test('create token store shows warning and lists it', async ({ page }) => {
	await localPool(page);
	await page.goto('/resources/secret-stores');
	await page.getByRole('button', { name: en.secretstores_create }).first().click();
	const drawer = page.getByRole('dialog', { name: en.secretstores_create });
	// a cancelled form keeps no typed secret: reopened, it starts empty
	await choose(drawer.getByLabel(en.secretstores_auth_method), en.secretstores_auth_token);
	await drawer.getByLabel(en.secretstores_secret).fill(token);
	await drawer.getByRole('button', { name: en.common_cancel }).click();
	await expect(drawer).toHaveCount(0);
	await page.getByRole('button', { name: en.secretstores_create }).first().click();
	await expect(drawer.getByLabel(en.secretstores_auth_method)).toHaveText(en.secretstores_auth_jwt);
	await choose(drawer.getByLabel(en.secretstores_auth_method), en.secretstores_auth_token);
	await expect(drawer.getByLabel(en.secretstores_secret)).toHaveValue('');
	await choose(drawer.getByLabel(en.secretstores_auth_method), en.secretstores_auth_jwt);

	await drawer.getByLabel(en.secretstores_name, { exact: true }).fill('e2e-token');
	await drawer.getByLabel(en.secretstores_address).fill('http://vault.example.com:8200');
	await expect(drawer.getByText(en.secretstores_http_warning)).toBeVisible();
	await drawer.getByLabel(en.secretstores_address).fill('https://vault.example.com:8200');
	await expect(drawer.getByText(en.secretstores_http_warning)).toHaveCount(0);
	await choose(drawer.getByLabel(en.secretstores_auth_method), en.secretstores_auth_token);
	await expect(drawer.getByText(en.secretstores_token_warning)).toBeVisible();
	await drawer.getByLabel(en.secretstores_secret).fill(token);
	// the checkbox input is visually hidden: its label takes the click
	await drawer.getByRole('group', { name: en.secretstores_pools }).getByText('local', { exact: true }).click();
	await expect(drawer.getByRole('checkbox', { name: 'local' })).toBeChecked();
	await drawer.getByRole('button', { name: en.secretstores_create }).click();
	await expect(drawer).toHaveCount(0);

	await page.reload();
	const row = page.getByRole('row').filter({ hasText: 'e2e-token' });
	await expect(row).toBeVisible();
	await expect(row.getByRole('cell', { name: 'token', exact: true })).toBeVisible();
	await expect(row.getByRole('cell', { name: 'local', exact: true })).toBeVisible();
	await expect(page.locator('body')).not.toContainText(token);

	// the edit form keeps the stored secret without showing it
	await row.getByRole('button', { name: 'e2e-token' }).click();
	const edit = page.getByRole('dialog', { name: 'e2e-token' });
	await expect(edit.getByLabel(en.secretstores_secret)).toHaveValue('');
	await expect(edit.getByText(en.secretstores_secret_keep)).toBeVisible();
	await expect(edit.getByLabel(en.secretstores_name, { exact: true })).toHaveCount(0);
	await expect(page.locator('input, textarea').evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value))).resolves.not.toContain(token);
});

test('resource credential reference', async ({ page }) => {
	const id = await storeAndResource(page, 'e2e-ref', 'e2e-vault-ref');
	const ref = 'vault://e2e-ref/secret/app#password';
	await page.goto(`/resources/${id}`);
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await page.getByRole('tab', { name: en.resources_credential_mode_ref }).first().click();
	await page.getByLabel(en.resources_credential_ref, { exact: true }).fill(ref);
	await page.getByRole('button', { name: en.cred_save }).first().click();
	const current = page.getByText(en.resources_credential_ref_current.replace('{ref}', ref));
	await expect(current).toBeVisible();
	await expect(page.getByText(en.cred_set_password)).toBeVisible();
	await page.reload();
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await expect(current).toBeVisible();
});

test('delete store in use shows error', async ({ page }) => {
	const id = await storeAndResource(page, 'e2e-ref', 'e2e-vault-ref');
	await rpc(page, 'werbot.v1.ResourceService/SetCredential', { resourceId: id, kind: 'password', ref: 'vault://e2e-ref/secret/app#password' });
	await page.goto('/resources/secret-stores');
	const row = page.getByRole('row').filter({ hasText: 'e2e-ref' });
	await row.getByRole('button', { name: en.common_more }).click();
	await page.getByRole('menuitem', { name: en.secretstores_delete, exact: true }).click();
	await page.getByRole('dialog', { name: en.secretstores_delete }).getByRole('button', { name: en.secretstores_delete }).click();
	await expect(page.getByText(en.secretstores_delete_in_use)).toBeVisible();
	await expect(row).toBeVisible();
});

test('agent credential reference', async ({ page }) => {
	const id = await storeAndResource(page, 'e2e-ref', 'e2e-vault-agent', 'postgres', pgConfig);
	const ref = 'vault://e2e-ref/secret/agent#password';
	await page.goto(`/resources/${id}`);
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	const block = page.getByRole('region', { name: en.resources_agent_credential });
	await block.getByRole('tab', { name: en.resources_credential_mode_ref }).click();
	await block.getByLabel(en.resources_credential_ref, { exact: true }).fill(ref);
	await block.getByRole('button', { name: en.cred_save }).click();
	const current = block.getByText(en.resources_credential_ref_current.replace('{ref}', ref));
	await expect(current).toBeVisible();
	await page.reload();
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await expect(current).toBeVisible();
	// the primary slot stays empty
	await expect(page.getByText(en.cred_not_set, { exact: true })).toBeVisible();
});
