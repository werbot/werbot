import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { loginAsOwner } from './support/auth';
import { removeNamed, rpc } from './support/rpc';
import { openNew } from './support/resources';

test.afterEach(({ page }) => removeNamed(page, 'GatewayService', 'Gateway', 'gateways', 'e2e-form-pool'));

// With two pools the form shows a pool select next to the name. It arrives after the pool list loads, possibly while
// the name is being typed: the name field must stay the same element, or it loses focus and the rest of the text.
test('the name field keeps focus and text when the pool list arrives', async ({ page }) => {
	await loginAsOwner(page);
	await rpc(page, 'werbot.v1.GatewayService/CreateGateway', { name: 'e2e-form-pool' });
	let release!: () => void;
	const gate = new Promise<void>((r) => (release = r));
	await page.route('**/werbot.v1.GatewayService/ListGateways', async (route) => {
		const response = await route.fetch();
		await gate;
		await route.fulfill({ response });
	});
	await openNew(page);
	const name = page.getByLabel(en.resources_name);
	await name.evaluate((el) => ((el as HTMLElement).dataset.tag = 'orig'));
	await name.click();
	await page.keyboard.type('e2e-gra');
	await expect(page.getByLabel(en.resources_gateway_label)).toHaveCount(0);
	release();
	await expect(page.getByLabel(en.resources_gateway_label)).toBeVisible();
	await page.keyboard.type('fana');
	await expect(name).toHaveAttribute('data-tag', 'orig'); // the same element: not recreated
	await expect(name).toHaveValue('e2e-grafana');
	await expect(name).toBeFocused();
});
