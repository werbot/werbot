import { randomBytes } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { rpc } from './support/rpc';
import { shot } from './support/screens';
import { ed25519HostKey, enrollSignature } from './support/sshkey';

const HOSTS = 'werbot.v1.HostService';
const CAS = 'werbot.v1.CAService';

type CA = { purpose: string; generation?: number; rotationState: string };
const hostCA = async (page: Page): Promise<CA> => ((await rpc<{ cas: CA[] }>(page, `${CAS}/ListCAs`, {})).cas).find((c) => c.purpose === 'host')!;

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
	await page.goto('/hosts/tokens');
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

	await page.goto('/hosts');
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
	await page.goto('/settings/ca');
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
