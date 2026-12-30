import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext } from './support/auth';
import { rpc } from './support/rpc';

// unique names: a retry finds no leftover of the try before it
const RUN = Date.now();

const setOrgCreation = (page: Parameters<typeof rpc>[0], value: 'admins' | 'users') =>
	rpc(page, 'werbot.v1.InstanceService/UpdateInstanceSettings', { settings: { orgCreation: value }, updateMask: 'orgCreation' });

// The setup owner is the instance admin of the stand.
test.describe('org creation', () => {
	// a hook, not a finally: it runs after a timeout too
	test.afterEach(async ({ page }) => {
		await setOrgCreation(page, 'admins');
	});

	test('instance admin enables org creation and creates an organization', async ({ page }) => {
		const name = `Instance ${RUN}`;
		await loginAsOwner(page);
		await page.goto('/');
		await page.getByRole('link', { name: en.instance_title, exact: true }).click();
		await expect(page).toHaveURL('/instance/organizations');

		await test.step('every user may create organizations', async () => {
			await page.goto('/instance/settings');
			const toggle = page.getByRole('switch', { name: en.instance_settings_org_creation_users });
			await expect(toggle).not.toBeChecked();
			// the switch input is visually hidden: click its label
			await toggle.locator('xpath=ancestor::label').click();
			await expect(toggle).toBeChecked();
			await page.getByRole('button', { name: en.settings_save, exact: true }).click();
			await expect(page.getByText(en.settings_saved)).toBeVisible();
			const r = await rpc(page, 'werbot.v1.InstanceService/GetInstanceSettings', {});
			expect(r.settings.orgCreation).toBe('users');
		});

		await test.step('an organization with an invited owner', async () => {
			await page.goto('/instance/organizations');
			await page.getByRole('button', { name: en.instance_orgs_create, exact: true }).click();
			const dialog = page.getByRole('dialog', { name: en.instance_orgs_create });
			await dialog.getByLabel(en.org_create_name, { exact: true }).fill(name);
			await dialog.getByLabel(en.instance_orgs_owner_email, { exact: true }).fill(`pw-instance-${RUN}@example.com`);
			await dialog.getByRole('button', { name: en.instance_orgs_create, exact: true }).click();
			await expect(page.getByText(en.instance_orgs_created)).toBeVisible();
			// the caller does not become a member: the row shows no members until the invitation is accepted
			const row = page.getByRole('row').filter({ hasText: name });
			await expect(row).toBeVisible();
			await expect(row.getByRole('cell').nth(2)).toHaveText('0');
		});
	});
});

// Verify is never pressed here: it makes the server look the record up in real DNS.
test('domain shows its txt record', async ({ page }) => {
	const domain = `pw-${RUN}.example.test`;
	await loginAsOwner(page);
	await page.goto('/settings/domains');
	await page.getByRole('button', { name: en.domains_add, exact: true }).first().click();
	const add = page.getByRole('dialog', { name: en.domains_add });
	await add.getByLabel(en.domains_domain, { exact: true }).fill(domain);
	await add.getByRole('button', { name: en.domains_add, exact: true }).click();

	try {
		const record = page.getByRole('dialog', { name: `${en.domains_record}: ${domain}` });
		await expect(record.getByText(`_werbot-challenge.${domain}`, { exact: true })).toBeVisible();
		const { domains } = await rpc(page, 'werbot.v1.OrganizationService/ListDomains', {});
		const token = domains.find((d: { domain: string }) => d.domain === domain).token;
		await expect(record.getByText(`werbot-verify=${token}`, { exact: true })).toBeVisible();
		await record.getByRole('button', { name: en.domains_done, exact: true }).click();

		const row = page.getByRole('row').filter({ hasText: domain });
		await expect(row.getByText(en.domains_status_pending, { exact: true })).toBeVisible();
	} finally {
		const { domains } = await rpc(page, 'werbot.v1.OrganizationService/ListDomains', {});
		for (const d of domains.filter((d: { domain: string }) => d.domain === domain)) await rpc(page, 'werbot.v1.OrganizationService/DeleteDomain', { id: d.id });
	}
});

test('a member without the instance admin flag is sent home from the instance pages', async ({ page }) => {
	await page.goto('/login');
	await loginWithNext(page, BOB);
	await expect(page).toHaveURL('/');
	await expect(page.getByRole('link', { name: en.instance_title, exact: true })).toHaveCount(0);
	await page.goto('/instance/organizations');
	await expect(page).toHaveURL('/');
});
