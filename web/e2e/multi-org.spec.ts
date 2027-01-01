import { createHash, randomBytes } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { OWNER, loginWithNext } from './support/auth';
import { trap } from './support/loopback';
import { rpc } from './support/rpc';

// unique per run: a hint that names two organizations matches none
const SECOND = `Second ${Date.now()}`;
const HOST = 'pw-org-host';

const orgName = async (page: Page) => (await rpc(page, 'werbot.v1.AuthService/GetSession', {})).organization.name as string;
// resolves once the browser has the cookie of the new session: a request of orgName with the old one gets 401
const switched = (page: Page) => page.waitForResponse('**/werbot.v1.AuthService/SwitchOrganization');
const openMenu = (page: Page) => page.getByRole('button', { name: en.nav_profile, exact: true }).click();

function authorizeURL(redirectURI: string, org: string): string {
	const challenge = createHash('sha256').update(randomBytes(32).toString('base64url')).digest('base64url');
	return (
		'/oauth/authorize?' +
		new URLSearchParams({
			client_id: 'werbot-cli',
			response_type: 'code',
			scope: 'openid offline_access',
			redirect_uri: redirectURI,
			state: 'pw-state',
			code_challenge: challenge,
			code_challenge_method: 'S256',
			werbot_hostname: HOST,
			werbot_org: org
		})
	);
}

// One sign-in of its own (the test's context, not the cached owner cookie):
// a switch replaces the session it runs in.
test('a second organization: create, switch there and back, CLI consent switches to it', async ({ page }) => {
	await page.goto('/login');
	await loginWithNext(page);
	await expect(page).toHaveURL('/');
	expect(await orgName(page)).toBe(OWNER.org);

	await test.step('the instance admin creates an organization and lands in it', async () => {
		await openMenu(page);
		await page.getByRole('menuitem', { name: en.org_create, exact: true }).click();
		const dialog = page.getByRole('dialog', { name: en.org_create });
		await dialog.getByLabel(en.org_create_name).fill(SECOND);
		const done = switched(page);
		await dialog.getByRole('button', { name: en.org_create, exact: true }).click();
		await done;
		await expect.poll(() => orgName(page)).toBe(SECOND);
		await expect(page).toHaveURL('/');
	});

	await test.step('switching back reloads the other tabs of the browser', async () => {
		const other = await page.context().newPage();
		await other.goto('/resources/hosts');
		// the shell, and with it the listener of the profile menu, is mounted
		await expect(other.getByRole('button', { name: en.nav_profile, exact: true })).toBeVisible();
		const reloaded = other.waitForEvent('load');
		await openMenu(page);
		const done = switched(page);
		await page.getByRole('menuitem', { name: OWNER.org, exact: true }).click();
		await done;
		await expect.poll(() => orgName(page)).toBe(OWNER.org);
		await reloaded;
		await other.close();
	});

	await test.step('CLI consent naming the other organization switches before it approves', async () => {
		const cli = await trap();
		try {
			await page.goto(authorizeURL(cli.uri, SECOND.toUpperCase()));
			await expect(page.getByText(HOST, { exact: true }).first()).toBeVisible();
			await expect(page.getByText(SECOND)).toBeVisible();
			await page.getByRole('button', { name: en.cli_authorize_approve }).click();
			const q = await cli.query;
			expect(q.get('code')).toBeTruthy();
			expect(q.get('state')).toBe('pw-state');
			// the callback has the request before the browser has the page: the next goto would fail on that navigation
			await page.waitForURL((u) => u.href.startsWith(cli.uri));
		} finally {
			cli.close();
		}
		// the browser stays where it approved: switching back would end the CLI's code
		expect(await orgName(page)).toBe(SECOND);
	});

	await test.step('a hint naming no membership offers no approval', async () => {
		const cli = await trap();
		try {
			await page.goto(authorizeURL(cli.uri, 'No such organization'));
			await expect(page.getByText(en.org_hint_not_member)).toBeVisible();
			await expect(page.getByRole('button', { name: en.cli_authorize_approve })).toHaveCount(0);
		} finally {
			cli.close();
		}
	});
});
