import { expect, test, type Page } from '@playwright/test';
import { GetResourceResponseSchema } from '../src/lib/gen/werbot/v1/resource_pb';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { answer } from './support/fake';
import { expectNoModalScroll, openNew } from './support/resources';
import { removeNamed } from './support/rpc';
import { choose } from './support/select';
import { shot } from './support/screens';

const NAME = 'e2e-kube';

test.afterEach(({ page }) => removeNamed(page, 'ResourceService', 'Resource', 'resources', NAME));

const newCluster = async (page: Page) => {
	await loginAsOwner(page);
	await openNew(page, en.resources_type_kubernetes, en.resources_category_containers);
	await page.getByLabel(en.resources_name).fill(NAME);
};

async function addMapping(page: Page, groups: string) {
	await page.getByRole('button', { name: en.resources_kube_group_add }).click();
	await choose(page.getByLabel(en.resources_site_role_team), en.resources_kube_everyone);
	await page.getByLabel(en.resources_kube_group_names).fill(groups);
}

const save = (page: Page) => page.getByRole('button', { name: en.resources_save });

// Nothing is saved here: an in_cluster resource has no address of its own to give it.
test('create in_cluster resource shows helm command', async ({ page }) => {
	await newCluster(page);
	await addMapping(page, 'viewers');
	await page.getByRole('button', { name: en.resources_kube_join_token }).click();
	const command = page.locator('code').filter({ hasText: 'helm install' });
	await expect(command).toContainText('--set kubernetes.inCluster=true --set https.enabled=true --set service.enabled=true');
	await expect(command).toContainText(`--set-json 'kubernetes.groups=["viewers"]'`);
	// the command holds a live token
	await shot(page, 'screens/kubernetes/resource-form.png', [command]);
});

test('the start state of both modes fits a laptop screen', async ({ page }) => {
	await page.setViewportSize({ width: 1280, height: 720 });
	await newCluster(page);
	// enabled once the pool and the version of the server have arrived
	await expect(page.getByRole('button', { name: en.resources_kube_join_token })).toBeEnabled();
	await expectNoModalScroll(page);
	await shot(page, 'screens/kubernetes/wizard-in-cluster.png');
	await choose(page.getByLabel(en.resources_kube_mode), en.resources_kube_mode_kubeconfig);
	await expect(page.getByLabel(en.resources_kube_server)).toBeVisible();
	await expectNoModalScroll(page);
	await shot(page, 'screens/kubernetes/wizard-kubeconfig.png');
});

test('cloud modes are disabled', async ({ page }) => {
	await newCluster(page);
	await page.getByLabel(en.resources_kube_mode).click();
	for (const name of ['EKS', 'GKE', 'AKS'])
		await expect(page.getByRole('option', { name: en.resources_kube_mode_unavailable.replace('{name}', name) })).toBeDisabled();
});

test('system group requires confirmation', async ({ page }) => {
	await newCluster(page);
	await choose(page.getByLabel(en.resources_kube_mode), en.resources_kube_mode_kubeconfig);
	await page.getByLabel(en.resources_kube_server).fill('https://k8s.example.test:6443');
	await addMapping(page, 'system:test-group');
	await expect(page.getByText(en.resources_kube_system_warning)).toBeVisible();
	await expect(save(page)).toBeDisabled();
	// the checkbox input is visually hidden: its label takes the click
	await page.getByText(en.resources_kube_allow_system, { exact: true }).click();
	await expect(page.getByRole('checkbox', { name: en.resources_kube_allow_system })).toBeChecked();
	await save(page).click();
	await expect(page).toHaveURL(/\/resources\/[0-9a-f-]{36}/);
	await expect(page.getByText(`werbot kube login ${NAME}`)).toBeVisible();
	await page.getByRole('tab', { name: en.resources_tab_credentials }).click();
	await expect(page.getByText(en.cred_kubeconfig_warning)).toBeVisible();
	await expect(page.getByLabel(en.cred_kind_kubeconfig, { exact: true })).toBeVisible();
	await shot(page, 'screens/kubernetes/resource-credentials.png');
});

test('the kubeconfig form says why Save is disabled', async ({ page }) => {
	await newCluster(page);
	await choose(page.getByLabel(en.resources_kube_mode), en.resources_kube_mode_kubeconfig);
	await expect(save(page)).toBeDisabled();
	await expect(page.getByText(en.resources_kube_server_required)).toBeVisible();
	await page.getByLabel(en.resources_kube_server).fill('https://k8s.example.test:6443');
	await expect(save(page)).toBeEnabled();
});

// this case and the sessions ones answer the calls themselves: a test has no cluster to check
test('resource page shows health warnings', async ({ page }) => {
	await loginAsOwner(page);
	const id = '019a0000-0000-7000-8000-00000000c001';
	const warnings = ['excess:bind', 'legacy_token', 'users_unconfirmed', '<b>new_code</b>'];
	await page.route('**/werbot.v1.ResourceService/GetResource', (r) =>
		answer(r, GetResourceResponseSchema, { resource: { id, name: NAME, type: 'kubernetes', health: { warnings, version: 'v1.36.1' } } })
	);
	await page.goto(`/resources/${id}`);
	await expect(page.getByText('v1.36.1')).toBeVisible();
	await expect(page.getByText(en.resources_kube_warning_excess_bind)).toBeVisible();
	await expect(page.getByText(en.resources_kube_warning_legacy_token)).toBeVisible();
	await expect(page.getByText(en.resources_kube_warning_users_unconfirmed)).toBeVisible();
	// an unknown code is text, not markup
	await expect(page.getByText('<b>new_code</b>')).toBeVisible();
	await shot(page, 'screens/kubernetes/resource-warnings.png');
});
