import { execFileSync } from 'node:child_process';
import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner, loginWithNext } from './support/auth';
import { removeNamed, rpc } from './support/rpc';
import { shot } from './support/screens';

const POOL = 'e2e-idp-pool';
const APP = 'e2e-idp-app';
// never resolves: the test reads the request the browser makes, not an answer
const ORIGIN = `https://${APP}.apps.e2e.test`;
const SECRET = /^wsec_[A-Za-z0-9_-]{43}$/;

// a failed step leaves the resource and the pool behind
test.afterEach(async ({ page }) => {
	await removeNamed(page, 'ResourceService', 'Resource', 'resources', APP);
	await removeNamed(page, 'GatewayService', 'Gateway', 'gateways', POOL);
});

// a site resource of a pool with an apps domain, which the owner may open
async function createApp(page: Page): Promise<string> {
	const { gateway } = await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: POOL });
	// a fresh *.apps.e2e.test pair; no private key is kept in the repository
	const { cert, key } = JSON.parse(execFileSync('go', ['run', './internal/e2e/appscert'], { cwd: '..', encoding: 'utf8' }));
	await rpc(page, 'werbot.v1.GatewayService/SetAppsDomain', { gatewayId: gateway.id, domain: 'apps.e2e.test', certPem: cert, keyPem: key });
	const { resource } = await rpc(page, 'werbot.v1.ResourceService/CreateResource', {
		name: APP,
		type: 'site',
		gatewayId: gateway.id,
		config: { '@type': 'type.googleapis.com/werbot.connector.site.v1.Config', upstream: 'https://grafana.e2e.test' }
	});
	const { user } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
	await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: resource.id });
	return resource.id;
}

// the secret dialog: shown once, copied by its button, gone from the page after closing.
// Assertions compare to booleans: a failure must not print the secret.
async function takeSecret(page: Page, screenshot?: string): Promise<string> {
	const dialog = page.getByRole('dialog', { name: en.idp_oidc_secret_title });
	await expect(dialog.getByText(en.idp_oidc_secret_once)).toBeVisible();
	const code = dialog.locator('code');
	await expect(code).toBeVisible();
	const secret = (await code.textContent())!;
	expect(SECRET.test(secret)).toBe(true);
	await dialog.getByRole('button', { name: en.idp_oidc_copy }).click();
	await expect.poll(async () => (await page.evaluate(() => navigator.clipboard.readText())) === secret).toBe(true);
	await expect(page.locator('.miso-modal-overlay').last()).toHaveCSS('opacity', '1');
	if (screenshot) await shot(page, screenshot, [code]);
	await dialog.getByRole('button', { name: 'Close' }).click();
	await expect(dialog).toHaveCount(0);
	await expect.poll(async () => (await page.content()).includes(secret)).toBe(false);
	return secret;
}

// what the application receives: the browser is sent back to it, on a domain that never resolves
async function answerOf(page: Page, login: string): Promise<URLSearchParams> {
	const back = page.waitForRequest((r) => r.url().startsWith(`${ORIGIN}/?`));
	await page.goto(login).catch(() => undefined);
	return new URL((await back).url()).searchParams;
}

test('oidc client card, app sign-in and its failure', async ({ page, context, browser, baseURL }) => {
	test.setTimeout(120_000);
	await context.grantPermissions(['clipboard-read', 'clipboard-write']);
	await page.setViewportSize({ width: 1440, height: 1200 });
	await loginAsOwner(page);
	const id = await createApp(page);
	await page.goto(`/resources/${id}`);
	const card = page.locator('.miso-settings-card').filter({ hasText: en.idp_oidc_title });
	const badge = page.getByText(en.idp_oidc_pkce_off, { exact: true });

	// enable: the secret once, then the client with the default address and PKCE on
	await card.getByRole('button', { name: en.idp_oidc_enable }).click();
	const first = await takeSecret(page, 'screens/idp/oidc-secret.png');
	await expect(card.locator('code').first()).toHaveText(/^wapp_[a-z2-7]{26}$/);
	const uris = card.getByLabel(en.idp_oidc_redirect_uris);
	await expect(uris).toHaveValue(`${ORIGIN}/`);
	const pkce = card.getByRole('switch', { name: en.idp_oidc_pkce });
	await expect(pkce).toBeChecked();
	await expect(badge).toHaveCount(0);
	await card.scrollIntoViewIfNeeded();
	await shot(page, 'screens/idp/oidc-card.png');

	// rotation asks first and shows another secret
	await card.getByRole('button', { name: en.idp_oidc_rotate }).click();
	await page.getByRole('dialog', { name: en.idp_oidc_rotate }).getByRole('button', { name: en.idp_oidc_rotate }).click();
	expect((await takeSecret(page)) !== first).toBe(true);

	// the application sends the browser to the authorization server; the login page finishes it without a screen
	const { client } = await rpc(page, 'werbot.v1.AppService/GetOIDCClient', { resourceId: id });
	const discovery = await (await page.request.get(client.discoveryUrl)).json();
	const login = new URL(discovery.authorization_endpoint);
	login.search = new URLSearchParams({
		client_id: client.clientId,
		redirect_uri: `${ORIGIN}/`,
		response_type: 'code',
		scope: 'openid email profile groups',
		state: 'e2e-state',
		code_challenge: 'E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM',
		code_challenge_method: 'S256'
	}).toString();
	const answer = await answerOf(page, login.href);
	expect(answer.get('error')).toBeNull();
	expect(answer.get('code')).toBeTruthy();
	expect(answer.get('state')).toBe('e2e-state');

	// a person who is not signed in: the login page first, then the same answer
	const anonymous = await browser.newContext({ baseURL });
	try {
		const fresh = await anonymous.newPage();
		const back = fresh.waitForRequest((r) => r.url().startsWith(`${ORIGIN}/?`));
		await fresh.goto(login.href);
		await expect(fresh).toHaveURL(/\/login\?next=%2Fapps%2Fauthorize%3Fid%3D[0-9a-f-]{36}$/);
		await loginWithNext(fresh);
		expect(new URL((await back).url()).searchParams.get('code')).toBeTruthy();
	} finally {
		await anonymous.close();
	}

	// PKCE off: the warning stays on the page, also on another tab after a reload
	await page.goto(`/resources/${id}`);
	await card.getByText(en.idp_oidc_pkce).click();
	await expect(pkce).not.toBeChecked();
	await card.getByRole('button', { name: en.settings_save }).click();
	await expect(badge).toBeVisible();
	await expect(uris).toHaveValue(`${ORIGIN}/`);
	await shot(page, 'screens/idp/pkce-off.png');
	await page.goto(`/resources/${id}?tab=credentials`);
	await expect(badge).toBeVisible();
	await expect(card).toHaveCount(0);

	// somebody deletes the client while the card is open: saving creates a new one and shows its secret
	await page.goto(`/resources/${id}`);
	await expect(uris).toHaveValue(`${ORIGIN}/`);
	await rpc(page, 'werbot.v1.AppService/DeleteOIDCClient', { resourceId: id });
	await card.getByText(en.idp_oidc_pkce).click();
	await card.getByRole('button', { name: en.settings_save }).click();
	await takeSecret(page);

	// disable: confirmed, the card offers a new client again
	await card.getByRole('button', { name: en.idp_oidc_disable }).click();
	await page.getByRole('dialog', { name: en.idp_oidc_disable }).getByRole('button', { name: en.idp_oidc_disable }).click();
	await expect(card.getByRole('button', { name: en.idp_oidc_enable })).toBeVisible();
	await expect(badge).toHaveCount(0);

	// a login request that does not exist (expired or used): one call, no retry, no redirect
	let approvals = 0;
	page.on('request', (r) => {
		if (r.url().endsWith('/werbot.v1.OAuthConsentService/ApproveAppAuthRequest')) approvals++;
	});
	await page.goto('/apps/authorize?id=01900000-0000-7000-8000-000000000000');
	// the toast and the page both say it
	await expect(page.getByText(en.apps_authorize_expired)).toHaveCount(2);
	await expect(page.getByRole('button', { name: en.common_retry })).toHaveCount(0);
	await expect(page).toHaveURL(/\/apps\/authorize\?id=/);
	await page.waitForLoadState('networkidle');
	expect(approvals).toBe(1);
	await shot(page, 'screens/idp/authorize-failed.png');

	// the address of the application changed during the sign-in: no retry either
	await page.route('**/werbot.v1.OAuthConsentService/ApproveAppAuthRequest', (r) =>
		r.fulfill({ status: 400, contentType: 'application/json', body: JSON.stringify({ code: 'failed_precondition', message: 'refused' }) })
	);
	await page.reload();
	await expect(page.getByText(en.apps_authorize_address)).toHaveCount(2);
	await expect(page.getByRole('button', { name: en.common_retry })).toHaveCount(0);
});
