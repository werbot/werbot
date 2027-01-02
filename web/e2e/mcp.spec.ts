import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { choose } from './support/select';
import { loginAsOwner } from './support/auth';
import { openNew } from './support/resources';
import { removeNamed, rpc } from './support/rpc';

test.afterEach(async ({ page }) => {
	const { policies = [] } = await rpc(page, 'werbot.v1.PolicyService/ListCustomPolicies', {});
	for (const p of policies.filter((p: { name: string }) => p.name.startsWith('mcp-e2e-mcp-'))) await rpc(page, 'werbot.v1.PolicyService/DeleteCustomPolicy', { id: p.id });
	for (const name of ['e2e-mcp', 'e2e-mcp-oauth']) await removeNamed(page, 'ResourceService', 'Resource', 'resources', name);
});

test('mcp resource, tools page and glob rule', async ({ page }) => {
	await loginAsOwner(page);

	// an mcp resource with headers credentials
	await openNew(page, en.resources_type_mcp, en.resources_category_applications);
	await page.getByLabel(en.resources_name).fill('e2e-mcp');
	await page.getByLabel(en.resources_mcp_url).fill('https://mcp.e2e.test/mcp');
	await choose(page.getByLabel(en.resources_mcp_auth_mode, { exact: true }), en.resources_mcp_auth_headers);
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	await expect(page.locator('code', { hasText: 'MCP: http://127.0.0.1:10443/mcp' })).toBeVisible();

	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await page.getByLabel(en.cred_kind_headers, { exact: true }).fill('{"X-Api-Key":"e2e"}');
	await page.getByRole('button', { name: en.cred_save }).click();
	await expect(page.getByText(en.cred_set_headers)).toBeVisible();

	// no session yet: no tools; a deny rule for every user on delete_*
	await page.getByRole('tab', { name: en.mcp_tools_title }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}\/mcp-tools$/);
	await expect(page.getByText(en.mcp_tools_empty)).toBeVisible();
	await page.getByLabel(en.mcp_rules_tool, { exact: true }).fill('delete_*');
	await page.getByRole('button', { name: en.mcp_rules_add }).click();
	await expect(page.getByRole('cell', { name: 'mcp-e2e-mcp-1', exact: true })).toBeVisible();

	await page.goto('/policies/custom');
	await page.getByRole('button', { name: 'mcp-e2e-mcp-1', exact: true }).click();
	await expect(page.getByLabel(en.policies_custom_cedar)).toHaveValue(/context\.tool like "delete_\*"/);

	// an oauth resource the owner may use shows on the dashboard with a connect button
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: 'e2e-mcp-oauth',
		type: 'mcp',
		config: { '@type': 'type.googleapis.com/werbot.connector.mcp.v1.Config', url: 'https://oauth.e2e.test/mcp', authMode: 'oauth' }
	});
	const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
	await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: resource.id });
	await page.goto('/');
	const card = page.locator('section').filter({ has: page.getByRole('heading', { name: en.mcp_connections_title }) });
	await expect(card.getByText('e2e-mcp-oauth')).toBeVisible();
	await expect(card.getByRole('button', { name: en.mcp_connect, exact: true })).toBeVisible();
});
