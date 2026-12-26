import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { latestEmailLink } from './support/mail';
import { rpc } from './support/rpc';
import { invite, newOrg, toast, verifyDomain } from './support/support-access';

const PROVIDER = 'Company IdP';

test.beforeEach(() => test.setTimeout(180_000)); // the first use compiles the fixture that verifies the domain
test.afterEach(async ({ browser }) => {
	for (const context of browser.contexts()) await context.close();
});

/** Signs in on the page as somebody whose address belongs to the company: it offers the provider, and the password behind the link. */
async function passwordByLink(page: Page, email: string, password: string): Promise<void> {
	await page.goto('/login');
	await page.getByLabel(en.field_email, { exact: true }).fill(email);
	await page.getByRole('button', { name: en.auth_email_continue, exact: true }).click();
	await expect(page.getByRole('button', { name: en.auth_sso_with.replace('{name}', PROVIDER) })).toBeVisible();
	const field = page.getByLabel(en.field_password, { exact: true });
	await expect(field).toHaveCount(0);
	await page.getByRole('button', { name: en.auth_with_password, exact: true }).click();
	await field.fill(password);
	await page.getByRole('button', { name: en.auth_login_submit, exact: true }).click();
}

test('a password opens the own organization although a company requires single sign-on for the domain', async ({ browser }) => {
	const domain = `pw-${Date.now()}.example.test`;
	const own = await newOrg(browser, 'Own', { domain });
	const company = await newOrg(browser, 'Company');
	const employee = await invite(browser, company, 'ROLE_MEMBER', domain);
	const signOut = (page: Page) => rpc(page, 'werbot.v1.AuthService/Logout', {});
	const signsIn = async () => {
		const { page, email, password } = own.owner;
		await signOut(page);
		await passwordByLink(page, email, password);
		await expect(page).toHaveURL('/');
		const session = await rpc(page, 'werbot.v1.AuthService/GetSession', {});
		expect([session.organization.name, session.role]).toEqual([own.name, 'ROLE_OWNER']);
	};

	await test.step('the company verifies the domain and requires single sign-on', async () => {
		const { page } = company.owner;
		await rpc(page, 'werbot.v1.IdentityProviderService/CreateIdentityProvider', {
			name: PROVIDER,
			issuer: 'http://127.0.0.1:9/realms/e2e',
			clientId: 'werbot',
			clientSecret: 'very-secret-value',
			enabled: true
		});
		await rpc(page, 'werbot.v1.OrganizationService/AddDomain', { domain });
		verifyDomain(domain);
		await signOut(employee.page); // while there is a session to end: the setting ends it too
		await rpc(page, 'werbot.v1.SettingsService/UpdateSettings', { settings: { ssoEnforced: true }, updateMask: 'ssoEnforced' });
	});

	await test.step('an owner of another organization signs in', signsIn);

	await test.step('the same as a member of the company too', async () => {
		const older = await latestEmailLink(own.owner.email, 'invite'); // of the own organization
		await rpc(company.owner.page, 'werbot.v1.MemberService/InviteMember', { email: own.owner.email, role: 'ROLE_MEMBER' });
		const token = (await latestEmailLink(own.owner.email, 'invite', older)).split('/').pop();
		await rpc(own.owner.page, 'werbot.v1.MemberService/AcceptInvite', { token });
		await signsIn();
	});

	await test.step('a member of the company only is refused as somebody without an account is', async () => {
		for (const [email, password] of [[employee.email, employee.password], [`nobody@${domain}`, employee.password]]) {
			const page = await (await browser.newContext()).newPage();
			await passwordByLink(page, email, password);
			await toast(page, en.auth_password_link_refused);
			await expect(page).toHaveURL('/login');
		}
	});
});
