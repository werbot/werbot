import { create, toBinary } from '@bufbuild/protobuf';
import { expect, test } from '@playwright/test';
import { GetFeaturesResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import { GetUsageResponseSchema } from '../src/lib/gen/werbot/v1/usage_pb';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext, OWNER } from './support/auth';
import { answer } from './support/rpc';

test('usage page lists the active owner', async ({ page }) => {
	await loginAsOwner(page);
	await page.locator('aside.pm').getByRole('link', { name: en.nav_settings, exact: true }).click();
	await page.locator('aside.cc').getByRole('link', { name: en.settings_usage_title, exact: true }).click();
	await expect(page).toHaveURL(/\/settings\/usage$/);

	// the owner signed in during this run, which is an audit event
	const row = page.getByRole('row').filter({ hasText: OWNER.name });
	await expect(row).toContainText(en.usage_kind_human);
	await expect(row).toContainText(/[A-Z][a-z]{2} \d{1,2}, \d{4}/);
	await expect(page.getByText(en.settings_usage_places)).toBeVisible();
	// the e2e server has no source of plans
	await expect(page.getByRole('row').filter({ hasText: en.limit_gateway_pools })).toContainText(en.usage_unlimited);

	const reload = page.waitForResponse((r) => r.url().endsWith('/werbot.v1.UsageService/GetUsage'));
	await page.getByRole('tab', { name: en.usage_period_days.replace('{days}', '365') }).click();
	expect((await reload).ok()).toBe(true);
	await expect(row).toBeVisible();
});

// the e2e server has no plan, so the answer of GetFeatures is made here
test('a full limit shows a banner and its value on the usage page', async ({ page }) => {
	await loginAsOwner(page);
	await page.route('**/werbot.v1.SystemService/GetFeatures', (r) => {
		const res = create(GetFeaturesResponseSchema, {
			plan: 'free',
			planState: 'free',
			planLimits: { active_humans: 5n, of_a_newer_server: 7n },
			usagePeriod: { humans: 5n }
		});
		return r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(GetFeaturesResponseSchema, res)) });
	});
	await page.goto('/settings/usage');

	const banner = en.limits_banner_active_humans.replace('{used}', '5').replace('{max}', '5');
	await expect(page.getByRole('status').filter({ hasText: banner })).toBeVisible();
	const limit = page.getByRole('row').filter({ hasText: en.limit_active_humans });
	await expect(limit.getByRole('cell', { name: '5', exact: true })).toBeVisible();
	await expect(page.getByText('of_a_newer_server')).toHaveCount(0);
});

test('a member is sent home from the usage page and asks for no usage', async ({ page }) => {
	const asked: string[] = [];
	page.on('request', (r) => r.url().includes('/werbot.v1.UsageService/') && asked.push(r.url()));
	await page.goto('/login');
	await loginWithNext(page, BOB);
	await expect(page).toHaveURL('/');
	await page.goto('/settings/usage');
	await expect(page).toHaveURL('/');
	await expect(page.getByRole('link', { name: en.settings_usage_title, exact: true })).toHaveCount(0);
	expect(asked).toEqual([]);
});

test.describe('in a browser west of Greenwich', () => {
	test.use({ timezoneId: 'America/Los_Angeles' });

	test('the last active day is the UTC day, written as other dates', async ({ page }) => {
		await loginAsOwner(page);
		await answer(page, '**/werbot.v1.UsageService/GetUsage', GetUsageResponseSchema, () => ({
			humans: 1n,
			subjects: [{ kind: 'human', id: '1', name: 'Ann', lastDay: '2027-01-02' }]
		}));
		await page.goto('/settings/usage');
		await expect(page.getByRole('row').filter({ hasText: 'Ann' })).toContainText('Jan 2, 2027');
	});
});
