import { execFileSync } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { fileURLToPath } from 'node:url';
import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner, loginWithNext } from './support/auth';
import { dbURL } from './support/db';
import { trap } from './support/loopback';
import { removeNamed, rpc } from './support/rpc';

const CLIENT_ID = 'https://mcp.playwright.test/client.json';

// seed caches the client's metadata document on the stand (24 h): authorize fetches nothing
function seed(redirectURI: string) {
	const doc = { client_id: CLIENT_ID, client_name: 'Playwright Client', redirect_uris: [redirectURI], token_endpoint_auth_method: 'none' };
	execFileSync('go', ['run', './internal/e2e/cimdseed', '-client-id', CLIENT_ID, '-document', JSON.stringify(doc)], {
		cwd: fileURLToPath(new URL('../..', import.meta.url)),
		env: { ...process.env, DATABASE_URL: dbURL },
		stdio: 'inherit'
	});
}

function authorizeURL(redirectURI: string, base: string): string {
	const challenge = createHash('sha256').update(randomBytes(32).toString('base64url')).digest('base64url');
	return (
		'/oauth/authorize?' +
		new URLSearchParams({
			client_id: CLIENT_ID,
			response_type: 'code',
			scope: 'mcp',
			resource: `${base}/mcp`,
			redirect_uri: redirectURI,
			state: 's',
			code_challenge: challenge,
			code_challenge_method: 'S256'
		})
	);
}

test('mcp client consent shows the agent; approve hands the client a code', async ({ page, baseURL }) => {
	test.setTimeout(120_000); // go run builds the seeder
	const client = await trap();
	try {
		seed(client.uri);
		await page.goto(authorizeURL(client.uri, baseURL!));
		await expect(page).toHaveURL(/\/login\?next=%2Fcli%2Fauthorize%3Fid%3D[0-9a-f-]{36}$/);
		await loginWithNext(page);
		await expect(page).toHaveURL(/\/cli\/authorize\?id=[0-9a-f-]{36}$/);
		await expect(page.getByRole('heading', { name: en.cli_authorize_agent_title })).toBeVisible();
		await expect(page.getByText('Playwright Client', { exact: true })).toBeVisible();
		await expect(page.getByText('playwright-client', { exact: true })).toBeVisible();
		await expect(page.getByText('mcp.playwright.test', { exact: true })).toBeVisible();
		await expect(page.getByText('127.0.0.1', { exact: true })).toBeVisible();
		await expect(page.getByText('1.0 MiB', { exact: true })).toBeVisible();
		await page.getByRole('button', { name: en.cli_authorize_approve }).click();
		const q = await client.query;
		expect(q.get('code')).toBeTruthy();
		expect(q.get('state')).toBe('s');
		expect(q.get('iss')).toBeTruthy();
	} finally {
		client.close();
		await removeNamed(page, 'AgentService', 'Agent', 'agents', 'playwright-client');
	}
});

test('a client outside the allowed domains gets the blocked state', async ({ page, baseURL }) => {
	test.setTimeout(120_000);
	const client = await trap();
	await loginAsOwner(page);
	try {
		seed(client.uri);
		await page.goto('/settings');
		await page.getByLabel(en.settings_mcp_client_domains).fill('corp.example');
		await page.getByRole('button', { name: en.settings_save }).first().click();
		await expect(page.getByText(en.settings_saved)).toBeVisible();

		await page.goto(authorizeURL(client.uri, baseURL!));
		await expect(page.getByText(en.cli_authorize_domain_blocked)).toBeVisible();
		await expect(page.getByRole('button', { name: en.cli_authorize_approve })).toHaveCount(0);
		await expect(page.getByRole('button', { name: en.cli_authorize_deny })).toHaveCount(0);
	} finally {
		client.close();
		// later specs share the organization: any public client again
		await rpc(page, 'werbot.v1.SettingsService/UpdateSettings', { settings: {}, updateMask: 'mcpAllowedClientDomains' });
	}
});
