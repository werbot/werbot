import { expect, test, type Page } from '@playwright/test';
import { create, toBinary } from '@bufbuild/protobuf';
import en from '../messages/en.json' with { type: 'json' };
import { GetFeaturesResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import { loginAsOwner } from './support/auth';
import { removeNamed, rpc } from './support/rpc';

const name = 'e2e-admin-cred';
const secret = 'e2e-admin-secret-value';

// GetFeatures answers features, as an edition with those modules would
function withFeatures(page: Page, features: string[]) {
	return page.route('**/werbot.v1.SystemService/GetFeatures', (r) =>
		r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(GetFeaturesResponseSchema, create(GetFeaturesResponseSchema, { features }))) })
	);
}

// openCredentials creates the ssh resource and opens its credentials tab.
async function openCredentials(page: Page) {
	const res = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name,
		type: 'ssh',
		config: { '@type': 'type.googleapis.com/werbot.connector.ssh.v1.Config', host: '10.0.0.7', login: 'root' }
	});
	await page.goto(`/resources/${res.resource.id}`);
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await expect(page.getByRole('button', { name: en.cred_save }).first()).toBeVisible();
}

test.beforeEach(async ({ page }) => {
	await loginAsOwner(page);
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', name);
});

test.afterEach(async ({ page }) => removeNamed(page, 'ResourceService', 'Resource', 'resources', name));

test('community edition shows no admin credential', async ({ page }) => {
	await openCredentials(page);
	await expect(page.getByText(en.resources_admin_credential_title)).toHaveCount(0);
});

test('other features show no admin credential', async ({ page }) => {
	await withFeatures(page, ['sso', 'secret_stores']);
	await openCredentials(page);
	await expect(page.getByText(en.resources_admin_credential_title)).toHaveCount(0);
});

for (const feature of ['dynamic_db_users', 'rotation']) {
	test(`${feature} shows the admin credential, write-only`, async ({ page }) => {
		await withFeatures(page, [feature]);
		await openCredentials(page);
		const section = page.locator('section', { hasText: en.resources_admin_credential_title });
		await expect(section).toBeVisible();
		await expect(section.getByText(en.cred_not_set)).toBeVisible();
		await section.getByLabel(en.resources_admin_username).fill('wb_admin');
		await section.getByLabel(en.cred_kind_password, { exact: true }).fill(secret);
		await section.getByRole('button', { name: en.cred_save }).click();
		await expect(section.getByText(en.cred_set_password)).toBeVisible();
		await expect(section.getByText('wb_admin', { exact: true })).toBeVisible();
		await page.reload();
		await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
		await expect(section.getByText('wb_admin', { exact: true })).toBeVisible();
		// the stored name is prefilled: a new password alone keeps it
		await expect(section.getByLabel(en.resources_admin_username)).toHaveValue('wb_admin');
		await section.getByLabel(en.cred_kind_password, { exact: true }).fill(secret + '2');
		await section.getByRole('button', { name: en.cred_save }).click();
		await expect(page.getByText(en.common_saved).first()).toBeVisible();
		await expect(section.getByText('wb_admin', { exact: true })).toBeVisible();
		await expect(page.locator('body')).not.toContainText(secret);
		await expect(page.locator('input').evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value))).resolves.not.toContain(secret);
		await section.getByRole('button', { name: en.cred_clear }).click();
		await expect(section.getByText(en.cred_not_set)).toBeVisible();
	});
}
