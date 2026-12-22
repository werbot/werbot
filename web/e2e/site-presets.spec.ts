import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { openNew } from './support/resources';
import { removeNamed, rpc } from './support/rpc';
import { shot } from './support/screens';
import { choose } from './support/select';

const CLOUD = 'e2e-digitalocean';
const GIT = 'e2e-gitea';
const DASH = 'e2e-grafana-preset';
const TEAM = 'e2e-preset-team';

// a failed step leaves the resources and the team behind
test.afterEach(async ({ page }) => {
	for (const name of [CLOUD, GIT, DASH]) await removeNamed(page, 'ResourceService', 'Resource', 'resources', name);
	await removeNamed(page, 'TeamService', 'Team', 'teams', TEAM);
});

const save = (page: Page) => page.getByRole('button', { name: en.resources_save, exact: true });
const badge = (page: Page) => page.getByText(en.resources_site_header_sso_unverified, { exact: true });

// the wizard and its form fit a laptop screen: the modal body does not scroll
async function expectNoModalScroll(page: Page) {
	const body = page.getByRole('dialog', { name: en.resources_new }).locator('.miso-modal__content');
	expect(await body.evaluate((el) => el.scrollHeight - el.clientHeight)).toBeLessThanOrEqual(0);
}

test('builtin presets, header SSO ack and badges', async ({ page }) => {
	await page.setViewportSize({ width: 1440, height: 800 });
	await loginAsOwner(page);

	// a cloud preset: fixed upstream, approval note, another address is pointed out
	await openNew(page, 'DigitalOcean API', en.resources_category_clouds);
	const upstream = page.getByLabel(en.resources_site_upstream);
	await expect(upstream).toHaveValue('https://api.digitalocean.com');
	await expect(page.getByText(en.resources_site_approval_note.replace('{classes}', `${en.class_destructive}, ${en.class_opaque}`))).toBeVisible();
	const otherAddress = page.getByText(en.resources_site_other_address.replace('{origin}', 'https://api.digitalocean.com'));
	await upstream.fill('https://proxy.e2e.test');
	await expect(otherAddress).toBeVisible();
	await upstream.fill('https://api.digitalocean.com');
	await expect(otherAddress).toHaveCount(0);
	await page.getByLabel(en.resources_name).fill(CLOUD);
	await expectNoModalScroll(page);
	await shot(page, 'screens/presets/cloud-form.png');
	// saved with a name that never resolves: the gateway health check dials every saved upstream
	await upstream.fill('https://proxy.e2e.test');
	await save(page).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	await expect(page.getByText(en.resources_preset_badge.replace('{name}', 'DigitalOcean API'))).toBeVisible();
	await expect(page.locator('code', { hasText: `werbot connect --exec ./do.sh ${CLOUD}` })).toBeVisible();
	await shot(page, 'screens/presets/cloud-resource.png');

	// the credential form starts with the kind of the preset
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await expect(page.getByLabel(en.cred_kind)).toContainText(en.cred_kind_api_key);

	// a preset that waits for the Werbot OIDC provider cannot be picked
	await page.goto('/resources');
	await page.getByRole('button', { name: en.resources_new }).click();
	await page.getByRole('button', { name: en.resources_category_applications, exact: true }).click();
	const argo = page.getByRole('button', { name: /^Argo CD/ });
	await expect(argo).toBeDisabled();
	await expect(argo).toContainText(en.presets_requires_oidc);
	await expectNoModalScroll(page);
	await shot(page, 'screens/presets/application-tiles.png');

	// header SSO: saving waits for the acknowledgement
	await openNew(page, 'Gitea / Forgejo', en.resources_category_applications);
	await page.getByLabel(en.resources_name).fill(GIT);
	await upstream.fill('https://gitea.e2e.test');
	await expect(save(page)).toBeDisabled();
	await page.getByText(en.resources_site_header_sso_ack).click();
	const confirm = page.getByRole('dialog', { name: en.resources_site_header_sso_title });
	await expect(confirm).toContainText(en.resources_site_header_sso_warning);
	await expect(confirm.getByRole('button', { name: en.common_cancel })).toBeFocused();
	// Escape closes the confirmation only; the box stays unticked
	await page.keyboard.press('Escape');
	await expect(confirm).toHaveCount(0);
	const ack = page.getByRole('checkbox', { name: en.resources_site_header_sso_ack });
	await expect(ack).toBeFocused();
	await expect(ack).not.toBeChecked();
	await page.getByText(en.resources_site_header_sso_ack).click();
	await expect(page.locator('.miso-modal-overlay').last()).toHaveCSS('opacity', '1');
	await shot(page, 'screens/presets/header-sso-confirm.png');
	await confirm.getByRole('button', { name: en.resources_site_header_sso_confirm }).click();
	await expect(confirm).toHaveCount(0);
	await expect(ack).toBeChecked();
	await expect(ack).toBeFocused();
	await expect(upstream).toHaveValue('https://gitea.e2e.test');
	await expectNoModalScroll(page);
	await save(page).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	await expect(badge(page)).toBeVisible();
	await page.goto('/resources');
	await expect(page.getByRole('row', { name: new RegExp(GIT) }).getByText(en.resources_site_header_sso_unverified)).toBeVisible();
	await shot(page, 'screens/presets/list.png');

	// a JWT preset keeps the assertion on; a role rule survives a reload
	await rpc(page, 'werbot.v1.TeamService/CreateTeam', { name: TEAM });
	await openNew(page, 'Grafana', en.resources_category_applications);
	await page.getByLabel(en.resources_name).fill(DASH);
	await upstream.fill('https://grafana.e2e.test');
	// the wizard only says where the rest is set: it has to fit the screen
	await expect(page.getByText(en.resources_site_later_roles)).toBeVisible();
	await expect(page.getByRole('button', { name: en.resources_site_role_add })).toHaveCount(0);
	await expect(page.getByRole('switch', { name: en.resources_site_jwt })).toHaveCount(0);
	await expectNoModalScroll(page);
	await shot(page, 'screens/presets/grafana-form.png');
	await save(page).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}$/);
	const jwt = page.getByRole('switch', { name: en.resources_site_jwt });
	await expect(jwt).toBeChecked();
	await expect(jwt).toBeDisabled();
	await page.getByRole('button', { name: en.resources_site_role_add }).click();
	await choose(page.getByLabel(en.resources_site_role_team, { exact: true }), TEAM);
	await choose(page.getByLabel(en.resources_site_role_role, { exact: true }), 'Admin');
	// wait for the update itself: the toast of the creation may still be on screen
	const updated = page.waitForResponse((r) => r.url().endsWith('/werbot.v1.ResourceService/UpdateResource'));
	await save(page).click();
	expect((await updated).ok()).toBe(true);
	await shot(page, 'screens/presets/grafana-resource.png');
	await page.reload();
	await expect(page.getByLabel(en.resources_site_role_team, { exact: true })).toContainText(TEAM);
	await expect(page.getByLabel(en.resources_site_role_role, { exact: true })).toContainText('Admin');
});
