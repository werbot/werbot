import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { choose } from './support/select';
import { loginAsOwner } from './support/auth';
import { openMore, openNew } from './support/resources';
import { removeNamed } from './support/rpc';

const nosql = [
	{ type: 'redis' as const, name: 'e2e-redis', fill: (p: Page) => p.getByLabel(en.resources_ssh_host, { exact: true }).fill('cache.invalid'), hint: 'redis-cli -p 6379' },
	{
		type: 'mongodb' as const,
		name: 'e2e-mongodb',
		fill: (p: Page) => p.getByLabel(en.resources_ssh_host, { exact: true }).fill('docs.invalid'),
		hint: 'mongosh "mongodb://127.0.0.1:27017/?directConnection=true"'
	},
	{
		type: 'elasticsearch' as const,
		name: 'e2e-elasticsearch',
		fill: (p: Page) => p.getByLabel(en.resources_elasticsearch_url).fill('https://search.invalid:9200'),
		hint: 'curl http://127.0.0.1:9200/_cat/indices'
	}
];

test.afterEach(async ({ page }) => {
	for (const { name } of nosql) await removeNamed(page, 'ResourceService', 'Resource', 'resources', name);
});

for (const { type, name, fill, hint } of nosql) {
	test(`${type} resource is created and shows its connect hint`, async ({ page }) => {
		await loginAsOwner(page);
		await openNew(page, en[`resources_type_${type}`], en.resources_category_databases);
		await page.getByLabel(en.resources_name).fill(name);
		await fill(page);
		await page.getByRole('button', { name: en.resources_save, exact: true }).click();
		await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
		await expect(page.locator('code', { hasText: hint })).toBeVisible();
	});
}

test('elasticsearch takes an api key and never shows it again', async ({ page }) => {
	await loginAsOwner(page);
	await openNew(page, en.resources_type_elasticsearch, en.resources_category_databases);
	await page.getByLabel(en.resources_name).fill('e2e-elasticsearch');
	await page.getByLabel(en.resources_elasticsearch_url).fill('https://search.invalid:9200');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);

	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await choose(page.getByLabel(en.cred_kind, { exact: true }).first(), en.cred_kind_api_key);
	await page.getByLabel(en.cred_kind_api_key, { exact: true }).first().fill('e2e-api-key');
	await page.getByRole('button', { name: en.cred_save }).first().click();
	await expect(page.getByText(en.cred_set_api_key)).toBeVisible();
	await expect(page.getByLabel(en.cred_kind_api_key, { exact: true }).first()).toHaveValue('');
});

test('redis form refuses an empty host and a verify-ca without a CA', async ({ page }) => {
	await loginAsOwner(page);
	await openNew(page, en.resources_type_redis, en.resources_category_databases);
	await page.getByLabel(en.resources_name).fill('e2e-redis');
	const save = page.getByRole('button', { name: en.resources_save, exact: true });
	await expect(save).toBeDisabled();
	await page.getByLabel(en.resources_ssh_host, { exact: true }).fill('cache.invalid');
	await expect(save).toBeEnabled();
	await openMore(page);
	await choose(page.getByLabel(en.resources_postgres_sslmode, { exact: true }), en.resources_postgres_ssl_verify_ca);
	await expect(save).toBeDisabled();
});
