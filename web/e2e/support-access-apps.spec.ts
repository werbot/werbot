import { expect, test, type Page } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { rpc } from './support/rpc';
import { approve, ask, myRequests, newOrg, openCustomer, row, sent, supportPerson, type Person } from './support/support-access';

test.beforeEach(() => test.setTimeout(180_000));
test.afterEach(async ({ browser }) => {
	for (const context of browser.contexts()) await context.close();
});

const config = (type: string, fields: object) => ({ '@type': `type.googleapis.com/werbot.connector.${type}.v1.Config`, ...fields });

const wanted = [
	{ name: 'e2e-site', type: 'site', config: config('site', { upstream: 'https://grafana.e2e.test' }) },
	{ name: 'e2e-cluster', type: 'kubernetes', config: config('kubernetes', { mode: 'kubeconfig', server: 'https://10.0.0.1:6443' }) },
	{ name: 'e2e-console', type: 'gcp_console', config: config('gcp_console', { spEntityId: 'google.com/a/example.com', acsUrl: 'https://www.google.com/a/example.com/acs' }) }
];

/** The applications of the customer: one of each type that opens in a browser or with a token, by name. */
async function applications(owner: Person): Promise<Record<string, string>> {
	const { gateway } = await rpc(owner.page, 'werbot.v1.GatewayService/CreateGateway', { name: 'e2e-support-apps' });
	const ids: Record<string, string> = {};
	for (const { name, type, config } of wanted) {
		const gatewayId = type === 'gcp_console' ? {} : { gatewayId: gateway.id };
		const { resource } = await rpc(owner.page, 'werbot.v1.ResourceService/CreateResource', { name, type, config, ...gatewayId });
		ids[name] = resource.id;
	}
	return ids;
}

/** Lets p use the resources; the caller is the owner. */
async function bind(owner: Person, p: Person, ids: string[]): Promise<void> {
	const { user } = await rpc(p.page, 'werbot.v1.AuthService/GetSession', {});
	for (const resourceId of ids) await rpc(owner.page, 'werbot.v1.AccessService/CreateBinding', { subjectType: 'user', subjectId: user.id, resourceId });
}

const openLinks = (page: Page) => page.locator('a[href^="/apps/"]');

/** Opens the dashboard and waits for its card of terminals, which comes from the same answer as the applications. */
async function dashboard(page: Page): Promise<void> {
	await page.goto('/');
	await expect(page.getByText(en.dashboard_no_terminals)).toBeVisible();
}

test('support is offered no application, cluster or console that the server refuses', async ({ browser }) => {
	const b = await newOrg(browser);
	const sam = await supportPerson(browser);
	const owner = b.owner;
	const ids = await applications(owner);
	await myRequests(sam);
	await ask(sam.page, b.name, { admin: true });
	await sent(sam.page);
	await approve(owner, sam.name);
	await openCustomer(sam, b.name);
	for (const p of [owner, sam]) await bind(owner, p, Object.values(ids));

	await test.step('the server refuses them, with a binding too', async () => {
		for (const [method, name] of [['OpenApp', 'e2e-site'], ['OpenAppToken', 'e2e-cluster'], ['OpenConsole', 'e2e-console']])
			await expect(rpc(sam.page, `werbot.v1.AppService/${method}`, { resourceId: ids[name] })).rejects.toThrow('not allowed for support access');
	});

	await test.step('the lists', async () => {
		await dashboard(owner.page);
		await expect(openLinks(owner.page)).toHaveCount(2); // the site and the console: a cluster has no page
		await dashboard(sam.page);
		await expect(openLinks(sam.page)).toHaveCount(0);
		await expect(sam.page.getByRole('heading', { name: en.dashboard_apps })).toHaveCount(0);

		await sam.page.goto('/resources');
		for (const { name } of wanted) {
			await expect(row(sam.page, name)).toBeVisible();
			await expect(row(sam.page, name).getByRole('button')).toHaveCount(0);
		}
		await expect(openLinks(sam.page)).toHaveCount(0);
	});

	await test.step('the page of each', async () => {
		const offers: Record<string, (page: Page) => ReturnType<Page['getByText']>> = {
			'e2e-site': (page) => page.getByText(en.idp_oidc_title, { exact: true }),
			'e2e-cluster': (page) => page.getByText('werbot kube login e2e-cluster'),
			'e2e-console': (page) => page.getByText(en.idp_saml_title, { exact: true })
		};
		for (const [name, offer] of Object.entries(offers)) {
			await owner.page.goto(`/resources/${ids[name]}`);
			await expect(offer(owner.page)).toBeVisible(); // the owner has it, so support would
			await sam.page.goto(`/resources/${ids[name]}`);
			await expect(sam.page.getByRole('heading', { name })).toBeVisible();
			await expect(sam.page.getByRole('button', { name: en.resources_save }).first()).toBeVisible(); // the page is loaded
			await expect(offer(sam.page)).toHaveCount(0);
			await expect(openLinks(sam.page)).toHaveCount(0);
		}
	});
});
