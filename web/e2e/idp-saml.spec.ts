import { deflateRawSync } from 'node:zlib';
import { expect, test, type BrowserContext, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { OWNER, loginAsOwner } from './support/auth';
import { latestEmailLink } from './support/mail';
import { openNew } from './support/resources';
import { removeNamed, rpc } from './support/rpc';
import { shot } from './support/screens';

const GCP = 'e2e-idp-gcp';
const AZURE = 'e2e-idp-azure';
const POOL = 'e2e-idp-saml-pool';
// never resolves: the test reads the request the browser makes
const SP = 'https://sp.e2e.test/pool';
const ACS = 'https://acs.e2e.test/acs';
const TENANT = '0a1b2c3d-0000-4000-8000-000000000001';
const OTHER_TENANT = '0a1b2c3d-0000-4000-8000-000000000002';

test.afterEach(async ({ page }) => {
	for (const name of [GCP, AZURE]) await removeNamed(page, 'ResourceService', 'Resource', 'resources', name);
	await removeNamed(page, 'GatewayService', 'Gateway', 'gateways', POOL);
});

// nothing leaves the machine: every other host, the cloud portal and the ACS included, is answered here
async function keepLocal(context: BrowserContext) {
	await context.route(
		(url) => !['localhost', '127.0.0.1'].includes(url.hostname),
		(route) => route.fulfill({ contentType: 'text/html', body: '<title>stub</title>' })
	);
}

// the form the browser posts to the ACS. Assertions compare to booleans: a failure must not print the response.
async function postedBy(page: Page, open: () => Promise<unknown>): Promise<URLSearchParams> {
	const request = page.waitForRequest((r) => r.url() === ACS && r.method() === 'POST');
	await open();
	const form = new URLSearchParams((await request).postData() ?? '');
	await page.waitForURL(ACS);
	return form;
}

function authnRequest(ssoUrl: string, id: string, relayState: string): string {
	const xml =
		`<samlp:AuthnRequest xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ` +
		`ID="${id}" Version="2.0" IssueInstant="${new Date().toISOString()}"><saml:Issuer>${SP}</saml:Issuer></samlp:AuthnRequest>`;
	const url = new URL(ssoUrl);
	url.search = new URLSearchParams({ SAMLRequest: deflateRawSync(xml).toString('base64'), RelayState: relayState }).toString();
	return url.href;
}

const field = (page: Page, label: string) => page.getByLabel(label, { exact: true });

// a console page leaves at once: the navigation to it may be cut short by the sign-in itself
const visit = (page: Page, url: string) => page.goto(url).catch(() => undefined);

async function fillGcp(page: Page, name: string) {
	await openNew(page, en.resources_type_gcp_console, en.resources_category_clouds);
	await field(page, en.resources_name).fill(name);
	await field(page, en.resources_console_sp_entity_id).fill(SP);
	await field(page, en.resources_console_acs_url).fill(ACS);
}

// the owner's rule: a modal does not scroll (a text area scrolls its own text)
async function expectNoScroll(page: Page) {
	const fits = await page.locator('.miso-modal').evaluate((modal) =>
		[modal, ...modal.querySelectorAll('*')].every(
			(e) => e.tagName === 'TEXTAREA' || !/auto|scroll/.test(getComputedStyle(e).overflowY) || e.scrollHeight <= e.clientHeight
		)
	);
	expect(fits).toBe(true);
}

// a password reset proves the owner's mailbox and ends every session of the owner
async function verifyOwnerEmail(page: Page) {
	await rpc(page, 'werbot.v1.AuthService/RequestPasswordReset', { email: OWNER.email });
	const token = (await latestEmailLink(OWNER.email, 'reset-password')).split('/').pop()!;
	await rpc(page, 'werbot.v1.AuthService/ResetPassword', { token, newPassword: OWNER.password });
	await loginAsOwner(page);
}

async function create(page: Page): Promise<string> {
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	return page.url().split('/').pop()!;
}

test('cloud consoles: forms, identity provider card, sign-in and refusals', async ({ page, context }) => {
	test.setTimeout(180_000);
	await keepLocal(context);
	await page.setViewportSize({ width: 1440, height: 900 });
	await loginAsOwner(page);
	// a second pool: other resource types now offer a pool, a console must not
	await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: POOL });
	const { user, organization } = await rpc(page, 'werbot.v1.AuthService/GetSession', {});

	// GCP: no pool, no session limits, no scrolling in the modal
	await fillGcp(page, GCP);
	await expect(page.getByLabel(en.resources_gateway_label)).toHaveCount(0);
	await expect(page.getByLabel(en.resources_idle_timeout)).toHaveCount(0);
	await expectNoScroll(page);
	await shot(page, 'screens/idp/console-new.png');
	const gcp = await create(page);
	await expect(page.getByRole('tab')).toHaveText([en.resources_tab_settings, en.resources_tab_rules, en.resources_tab_access]);
	await expect(page.getByRole('img', { name: en.resources_health_unknown })).toHaveCount(0);
	await expect(page.getByLabel(en.resources_idle_timeout)).toHaveCount(0);

	// the card: addresses, certificate and its fingerprint
	const card = page.locator('.miso-settings-card').filter({ hasText: en.idp_saml_title });
	const entity = new RegExp(`/saml/${organization.id}/metadata$`);
	await expect(card.locator('code').first()).toHaveText(entity);
	const prints = card.getByText(/^SHA-256: [0-9a-f]{64}$/);
	await expect(prints).toHaveCount(1);
	const { metadataUrl, ssoUrl } = await rpc(page, 'werbot.v1.AppService/GetSAMLIdP', {});
	const metadata = await page.request.get(metadataUrl);
	expect(metadata.ok()).toBe(true);
	expect((await metadata.text()).includes('X509Certificate')).toBe(true);
	await card.scrollIntoViewIfNeeded();
	await shot(page, 'screens/idp/saml-card.png');

	// rotation: a next key, another one behind the card's back, then the promotion of the one shown
	const promote = card.getByRole('button', { name: en.idp_saml_rotate_promote });
	const confirm = async (title: string) => page.getByRole('dialog', { name: title }).getByRole('button', { name: title }).click();
	if (await promote.isDisabled()) {
		await card.getByRole('button', { name: en.idp_saml_rotate_start }).click();
		await confirm(en.idp_saml_rotate_start);
	}
	await expect(prints).toHaveCount(2);
	const stale = (await prints.nth(1).textContent())!;
	await rpc(page, 'werbot.v1.AppService/RotateSAMLKey', {});
	await promote.click();
	await confirm(en.idp_saml_rotate_promote);
	await expect(page.getByText(en.idp_saml_next_key_changed)).toBeVisible();
	await expect(prints.nth(1)).not.toHaveText(stale);
	const next = (await prints.nth(1).textContent())!;
	await promote.click();
	await confirm(en.idp_saml_rotate_promote);
	await expect(prints).toHaveText([next]);
	await expect(promote).toBeDisabled();

	// the dashboard button: the response goes to the registered ACS in a form, never in an address
	await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: gcp });
	await page.goto('/');
	const open = page.locator(`a[href="/apps/${gcp}/console"]`);
	await expect(open).toContainText(en.apps_open_console);
	await shot(page, 'screens/idp/dashboard-console.png');
	const clicked = await postedBy(page, () => open.click());
	expect(clicked.get('RelayState')).toBe('https://console.cloud.google/');
	expect(!!clicked.get('SAMLResponse')).toBe(true);

	// started by the cloud: the request and its RelayState come back unchanged, also an empty one
	for (const [id, relayState] of [['_e2e1', 'e2e relay & state=1'], ['_e2e2', '']]) {
		const answer = await postedBy(page, () => visit(page, authnRequest(ssoUrl, id, relayState)));
		expect(answer.get('RelayState')).toBe(relayState || null);
		expect(Buffer.from(answer.get('SAMLResponse') ?? '', 'base64').toString().includes(`InResponseTo="${id}"`)).toBe(true);
	}

	// a second console with the same entity ID and ACS URL is warned about
	await fillGcp(page, `${GCP}-twin`);
	const twin = en.resources_console_duplicate.replace('{names}', GCP);
	await expect(page.getByText(twin)).toBeVisible();
	await shot(page, 'screens/idp/console-duplicate.png');
	await field(page, en.resources_console_acs_url).fill(`${ACS}2`);
	await expect(page.getByText(twin)).toHaveCount(0);

	// Azure: the default entity ID follows the tenant
	await openNew(page, en.resources_type_azure_portal, en.resources_category_clouds);
	await field(page, en.resources_name).fill(AZURE);
	await field(page, en.resources_azure_portal_tenant_id).fill(TENANT);
	await expectNoScroll(page);
	await shot(page, 'screens/idp/console-azure.png');
	const azure = await create(page);
	const sp = field(page, en.resources_console_sp_entity_id);
	await page.reload();
	await expect(sp).toHaveValue(`https://login.microsoftonline.com/${TENANT}/`);
	await field(page, en.resources_azure_portal_tenant_id).fill(OTHER_TENANT);
	await expect(sp).toHaveValue('');
	await page.getByRole('button', { name: en.resources_save, exact: true }).click();
	await expect(page.getByText(en.common_saved)).toBeVisible();
	await page.reload();
	await expect(sp).toHaveValue(`https://login.microsoftonline.com/${OTHER_TENANT}/`);

	// Azure goes by the email, and the setup of the owner has not verified it: the toast and the page say so, no retry
	await rpc(page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId: azure });
	await page.goto(`/apps/${azure}/console`);
	await expect(page.getByText('your email is not verified: use "Forgot password?" on the sign-in page once')).toHaveCount(2);
	await expect(page.getByRole('button', { name: en.common_retry })).toHaveCount(0);
	await shot(page, 'screens/idp/console-email.png');
	await verifyOwnerEmail(page);

	// an Azure click only opens the portal of the tenant: Microsoft starts the sign-in
	await visit(page, `/apps/${azure}/console`);
	await page.waitForURL(`https://portal.azure.com/${OTHER_TENANT}`);

	// no such console: said by the toast and the page, no retry
	await page.goto('/apps/01900000-0000-7000-8000-000000000000/console');
	await expect(page.getByText(en.apps_console_refused)).toHaveCount(2);
	await expect(page.getByRole('button', { name: en.common_retry })).toHaveCount(0);

	// a rule asks for a second factor: the dialog once, then the page says what is needed
	await page.route('**/werbot.v1.AppService/OpenConsole', (r) =>
		r.fulfill({ status: 403, contentType: 'application/json', body: JSON.stringify({ code: 'permission_denied', message: 'mfa required' }) })
	);
	await page.route('**/werbot.v1.AuthService/BeginStepUp', (r) => r.fulfill({ contentType: 'application/proto', body: '' }));
	await page.goto(`/apps/${gcp}/console`);
	await page.getByRole('dialog', { name: en.auth_mfa_title }).getByRole('button', { name: en.common_cancel }).click();
	await expect(page.getByText(en.apps_console_mfa)).toHaveCount(2);
	await expect(page.getByRole('button', { name: en.common_retry })).toBeVisible();
	await shot(page, 'screens/idp/console-mfa.png');
});
