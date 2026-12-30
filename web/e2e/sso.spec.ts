import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext } from './support/auth';
import { rpc } from './support/rpc';

const IDPS = 'werbot.v1.IdentityProviderService';
const NAME = 'Read only IdP';

// Only an owner changes identity providers: an admin could sign in as an owner through one.
test('an admin sees identity providers without their actions', async ({ page, browser, baseURL }) => {
	await loginAsOwner(page);
	const { identityProvider } = await rpc(page, `${IDPS}/CreateIdentityProvider`, {
		name: NAME,
		issuer: 'http://127.0.0.1:9/realms/e2e',
		clientId: 'werbot',
		clientSecret: 'very-secret-value',
		claimsMapping: [{ claim: 'groups', regex: '^/ops$', role: 'admin' }]
	});
	await page.goto('/settings/sso');
	await expect(page.getByRole('button', { name: en.sso_new })).toBeVisible();
	await page.getByRole('button', { name: NAME, exact: true }).click();
	const ownerDrawer = page.getByRole('dialog', { name: NAME });
	await expect(ownerDrawer.getByRole('button', { name: en.settings_save })).toBeVisible();
	await expect(ownerDrawer.getByRole('button', { name: en.sso_delete })).toBeVisible();
	await ownerDrawer.getByRole('button', { name: en.common_cancel }).click();

	type Member = { role: string; user: { id: string; email: string } };
	const bob = (await rpc<{ members: Member[] }>(page, 'werbot.v1.MemberService/ListMembers', {})).members.find((m) => m.user.email === BOB.email)!;
	await rpc(page, 'werbot.v1.MemberService/UpdateMemberRole', { userId: bob.user.id, role: 'ROLE_ADMIN' });
	const bobContext = await browser.newContext({ baseURL });
	try {
		const bobPage = await bobContext.newPage();
		await bobPage.goto('/login');
		await loginWithNext(bobPage, BOB);
		await expect(bobPage).toHaveURL('/');
		await bobPage.goto('/settings/sso');
		await expect(bobPage.getByText(en.sso_owner_only)).toBeVisible();
		const row = bobPage.getByRole('row').filter({ hasText: NAME });
		await expect(row).toBeVisible();
		await expect(bobPage.getByRole('button', { name: en.sso_new })).toHaveCount(0);
		await expect(row.getByRole('button', { name: en.common_more })).toHaveCount(0);

		// the drawer shows the provider and its claim mapping read only
		await bobPage.getByRole('button', { name: NAME, exact: true }).click();
		const drawer = bobPage.getByRole('dialog', { name: NAME });
		await expect(drawer.getByLabel(en.sso_issuer)).toHaveValue('http://127.0.0.1:9/realms/e2e');
		await expect(drawer.getByLabel(en.sso_issuer)).toBeDisabled();
		await expect(drawer.getByLabel(en.sso_mapping_regex)).toHaveValue('^/ops$');
		await expect(drawer.getByLabel(en.sso_mapping_regex)).toBeDisabled();
		await expect(drawer.getByRole('button', { name: en.sso_mapping_add })).toHaveCount(0);
		await expect(drawer.getByRole('button', { name: en.settings_save })).toHaveCount(0);
		await expect(drawer.getByRole('button', { name: en.sso_delete })).toHaveCount(0);
		await drawer.getByRole('button', { name: en.common_cancel }).click();

		// the server refuses the admin as well
		const res = await bobPage.request.post(`/${IDPS}/DeleteIdentityProvider`, { data: { id: identityProvider.id } });
		expect(res.status()).toBe(403);
		const { identityProviders } = await rpc(bobPage, `${IDPS}/ListIdentityProviders`, {});
		expect(identityProviders.map((p: { id: string }) => p.id)).toContain(identityProvider.id);
	} finally {
		await bobContext.close();
		await rpc(page, 'werbot.v1.MemberService/UpdateMemberRole', { userId: bob.user.id, role: bob.role });
		await rpc(page, `${IDPS}/DeleteIdentityProvider`, { id: identityProvider.id });
	}
});

test('switching the only provider off asks first', async ({ page }) => {
	await loginAsOwner(page);
	// one that a failed spec left behind would not leave this one the last
	const stored = (await rpc(page, `${IDPS}/ListIdentityProviders`, {})).identityProviders ?? [];
	for (const p of stored) await rpc(page, `${IDPS}/DeleteIdentityProvider`, { id: p.id });
	const name = 'Last IdP';
	const { identityProvider } = await rpc(page, `${IDPS}/CreateIdentityProvider`, {
		name,
		issuer: 'http://127.0.0.1:9/realms/e2e',
		clientId: 'werbot',
		clientSecret: 'very-secret-value',
		enabled: true
	});
	// proto3 JSON leaves a false out
	const enabled = async () => (await rpc(page, `${IDPS}/GetIdentityProvider`, { id: identityProvider.id })).identityProvider.enabled ?? false;
	try {
		await page.goto('/settings/sso');
		await page.getByRole('button', { name, exact: true }).click();
		const drawer = page.getByRole('dialog', { name });
		// the checkbox input is visually hidden: its label takes the click
		await drawer.getByText(en.sso_enabled, { exact: true }).click();
		const save = drawer.getByRole('button', { name: en.settings_save });
		await save.click();

		const ask = page.getByRole('dialog', { name: en.sso_switch_off, exact: true });
		await expect(ask.getByText(en.sso_last_provider)).toBeVisible();
		// single sign-on is not required here, and the page knows it
		await expect(ask.getByText(en.sso_lockout_required)).toHaveCount(0);
		await ask.getByRole('button', { name: en.common_cancel }).click();
		await expect(ask).toHaveCount(0);
		expect(await enabled()).toBe(true);

		await save.click();
		await ask.getByRole('button', { name: en.sso_switch_off }).click();
		await expect(page.getByText(en.common_saved)).toBeVisible();
		expect(await enabled()).toBe(false);
	} finally {
		await rpc(page, `${IDPS}/DeleteIdentityProvider`, { id: identityProvider.id });
	}
});
