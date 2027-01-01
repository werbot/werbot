import { randomBytes } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext } from './support/auth';
import { rpc } from './support/rpc';
import { shot } from './support/screens';
import { ed25519HostKey, enrollSignature } from './support/sshkey';

const HOSTS = 'werbot.v1.HostService';
const CAS = 'werbot.v1.CAService';

type CA = { purpose: string; generation?: number; rotationState: string };
const caOf = async (page: Page, purpose: string): Promise<CA> => ((await rpc<{ cas: CA[] }>(page, `${CAS}/ListCAs`, {})).cas).find((c) => c.purpose === purpose)!;
const hostCA = (page: Page) => caOf(page, 'host');

// enroll registers a host through the public API, signed by its own host key (Ruling T5-a).
async function enroll(page: Page, token: string, hostname: string) {
	const key = ed25519HostKey();
	const principals = [`${hostname}.e2e.example`];
	return rpc<{ hostId: string }>(page, `${HOSTS}/Enroll`, {
		token,
		hostname,
		principals,
		hostKeys: [key.line],
		signature: enrollSignature(key, token, hostname, principals)
	});
}

test('join token is shown once and can be revoked', async ({ page }) => {
	await loginAsOwner(page);
	await page.goto('/resources/hosts/tokens');
	await page.getByRole('button', { name: en.host_tokens_create }).first().click();
	const dialog = page.getByRole('dialog', { name: en.host_tokens_create });
	await dialog.getByLabel(en.host_tokens_name).fill('e2e-ci');
	await dialog.getByLabel(en.host_tokens_labels).fill('env=e2e');
	await dialog.getByRole('button', { name: en.host_tokens_create }).click();
	const codes = dialog.locator('code');
	await expect(codes).toHaveCount(2);
	const token = (await codes.nth(0).textContent()) ?? '';
	expect(token).toMatch(/^wht_[A-Za-z0-9_-]{43}$/);
	await expect(codes.nth(1)).toHaveText(/^sudo werbot host enroll --server \S+ --token-file -$/); // token not in argv
	await shot(page, 'sdd/stage23-ssh-ca/screens/host-token-dialog.png');
	await dialog.getByRole('button', { name: 'Close', exact: true }).click();
	await expect(dialog).toHaveCount(0);
	await expect(page.locator('body')).not.toContainText(token);

	const row = page.getByRole('row', { name: /e2e-ci/ }).last();
	await expect(row).toContainText('env=e2e');
	await row.getByRole('button', { name: en.common_more }).click();
	await page.getByRole('menuitem', { name: en.host_tokens_revoke, exact: true }).click();
	await page.getByRole('dialog', { name: en.host_tokens_revoke }).getByRole('button', { name: en.host_tokens_revoke }).click();
	await expect(row.getByText(en.host_tokens_revoked, { exact: true })).toBeVisible();
});

test('host list, revoke and CA rotation', async ({ page }) => {
	await loginAsOwner(page);
	const { token } = await rpc<{ token: string }>(page, `${HOSTS}/CreateJoinToken`, { name: 'e2e-seed', maxUses: 2 });
	const suffix = randomBytes(4).toString('hex');
	await enroll(page, token, `e2e-a-${suffix}`);
	await enroll(page, token, `e2e-b-${suffix}`);

	await page.goto('/resources/hosts');
	const row = page.getByRole('row', { name: new RegExp(`e2e-a-${suffix}`) });
	await expect(row).toContainText(`e2e-a-${suffix}.e2e.example`);
	await row.getByRole('button', { name: en.common_more }).click();
	await page.getByRole('menuitem', { name: en.hosts_revoke, exact: true }).click();
	await page.getByRole('dialog', { name: en.hosts_revoke }).getByRole('button', { name: en.hosts_revoke }).click();
	await expect(row.getByText(en.hosts_revoked, { exact: true })).toBeVisible();
	await shot(page, 'sdd/stage23-ssh-ca/screens/hosts.png');

	// a run that failed mid-rotation leaves the host CA rotating
	if ((await hostCA(page)).rotationState === 'rotating') await rpc(page, `${CAS}/FinishRotation`, { purpose: 'host', force: true });
	const before = (await hostCA(page)).generation ?? 0;
	await page.goto('/resources/ca');
	const card = page.locator('section').filter({ hasText: en.ca_host_hint });
	await card.getByRole('button', { name: en.ca_rotate }).click();
	await page.getByRole('dialog').getByRole('button', { name: en.ca_start_rotation }).click();
	await expect(card.getByText(en.ca_state_rotating, { exact: true })).toBeVisible();
	// host b has not renewed since the rotation started: finishing needs force
	await expect(card.getByRole('button', { name: en.ca_finish_rotation })).toBeDisabled();
	await shot(page, 'sdd/stage23-ssh-ca/screens/ca.png');
	await card.getByRole('button', { name: en.ca_finish_anyway }).click();
	await page.getByRole('dialog', { name: en.ca_finish_anyway_title }).getByRole('button', { name: en.ca_finish_rotation }).click();
	await expect(card.getByText(en.ca_state_active, { exact: true })).toBeVisible();
	expect((await hostCA(page)).generation).toBe(before + 1);
});

test('CA cards per role and a user CA rotation with the built-in key', async ({ page, browser, baseURL }) => {
	await loginAsOwner(page);
	// a run that failed mid-rotation leaves the user CA rotating
	if ((await caOf(page, 'user')).rotationState === 'rotating') await rpc(page, `${CAS}/FinishRotation`, { purpose: 'user', force: true });
	await page.goto('/resources/ca');
	// the owner is the instance admin of the stand and also sees the OAuth signing key
	for (const name of [en.ca_user, en.ca_target, en.ca_host, en.ca_oauth]) await expect(page.getByText(name, { exact: true })).toBeVisible();
	await expect(page.getByText(en.ca_oauth_rotation_hint)).toBeVisible();

	const card = page.locator('section').filter({ hasText: en.ca_user_hint });
	await expect(card.getByText(en.ca_key_store_builtin, { exact: true })).toBeVisible();
	await card.getByRole('button', { name: en.ca_rotate }).click();
	const dialog = page.getByRole('dialog', { name: en.ca_rotate_title.replace('{name}', en.ca_user) });

	// a failed start keeps the dialog open: the rotation started elsewhere meanwhile
	await rpc(page, `${CAS}/StartRotation`, { purpose: 'user' });
	await dialog.getByRole('button', { name: en.ca_start_rotation }).click();
	await expect(page.getByText(en.error_failed_precondition)).toBeVisible();
	await dialog.getByRole('button', { name: en.common_cancel }).click(); // still open to cancel
	await rpc(page, `${CAS}/FinishRotation`, { purpose: 'user', force: true });
	await page.reload();
	await card.getByRole('button', { name: en.ca_rotate }).click();
	await expect(dialog.getByText(en.ca_rotate_confirm_user)).toBeVisible();
	// the core lists no key store: the choice is hidden
	await expect(dialog.getByText(en.ca_key_store, { exact: true })).toHaveCount(0);
	await dialog.getByRole('button', { name: en.ca_start_rotation }).click();
	await expect(card.getByText(en.ca_state_rotating, { exact: true })).toBeVisible();
	// certificates of the previous key stay valid for an hour: finishing early needs force
	await expect(card.getByRole('button', { name: en.ca_finish_rotation })).toBeDisabled();
	await card.getByRole('button', { name: en.ca_finish_anyway }).click();
	const force = page.getByRole('dialog', { name: en.ca_finish_anyway_title });
	await expect(force.getByText(en.ca_force_confirm_user)).toBeVisible();
	await force.getByRole('button', { name: en.ca_finish_rotation }).click();
	await expect(card.getByText(en.ca_state_active, { exact: true })).toBeVisible();

	// the finish window passes on an open page: Finish no longer needs force
	await page.clock.install();
	await rpc(page, `${CAS}/StartRotation`, { purpose: 'user' });
	await page.reload();
	await expect(card.getByRole('button', { name: en.ca_finish_rotation })).toBeDisabled();
	await page.clock.fastForward('01:01:30');
	await expect(card.getByRole('button', { name: en.ca_finish_rotation })).toBeEnabled();
	await expect(card.getByRole('button', { name: en.ca_finish_anyway })).toHaveCount(0);
	await rpc(page, `${CAS}/FinishRotation`, { purpose: 'user', force: true });

	// an admin manages the SSH CAs but not the OAuth signing key
	type Member = { role: string; user: { id: string; email: string } };
	const bob = (await rpc<{ members: Member[] }>(page, 'werbot.v1.MemberService/ListMembers', {})).members.find((m) => m.user.email === BOB.email)!;
	await rpc(page, 'werbot.v1.MemberService/UpdateMemberRole', { userId: bob.user.id, role: 'ROLE_ADMIN' });
	const bobContext = await browser.newContext({ baseURL });
	try {
		const bobPage = await bobContext.newPage();
		await bobPage.goto('/login');
		await loginWithNext(bobPage, BOB);
		await expect(bobPage).toHaveURL('/');
		await bobPage.goto('/resources/ca');
		await expect(bobPage.getByText(en.ca_user, { exact: true })).toBeVisible();
		await expect(bobPage.getByText(en.ca_host, { exact: true })).toBeVisible();
		await expect(bobPage.getByText(en.ca_oauth, { exact: true })).toHaveCount(0);
	} finally {
		await bobContext.close();
		await rpc(page, 'werbot.v1.MemberService/UpdateMemberRole', { userId: bob.user.id, role: bob.role });
	}
});
