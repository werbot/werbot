import { create, toBinary, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { expect, test, type Page } from '@playwright/test';
import { AuditSinkKindSchema, AuditSinkServiceListResponseSchema, AuditSinkServiceListSinkKindsResponseSchema } from '../src/lib/gen/werbot/v1/audit_pb';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext } from './support/auth';
import { rpc } from './support/rpc';
import { choose } from './support/select';
import { receiver } from './support/webhook';

const svc = 'werbot.v1.AuditSinkService/';

// the cleanup a failed step would skip
async function removeSink(page: Page, name: string) {
	const { sinks = [] } = await rpc<{ sinks?: { id: string; name: string }[] }>(page, svc + 'List', {});
	for (const s of sinks.filter((s) => s.name === name)) await rpc(page, svc + 'Delete', { id: s.id });
}

async function rowMenu(page: Page, name: string, item: string) {
	await page.getByRole('row').filter({ hasText: name }).getByRole('button', { name: en.common_more }).click();
	await page.getByRole('menuitem', { name: item, exact: true }).click();
}

// the core kinds as ListSinkKinds answers them
type Kind = MessageInitShape<typeof AuditSinkKindSchema>;
const CORE: Kind[] = [
	{ kind: 'otlp', formats: ['ocsf', 'native'] },
	{ kind: 'syslog', formats: ['ocsf', 'native', 'cef'] },
	{ kind: 'webhook', formats: ['ocsf', 'native'] }
];

// sinkKinds makes ListSinkKinds answer the core kinds plus extra
async function sinkKinds(page: Page, extra: Kind[]) {
	await page.route('**/werbot.v1.AuditSinkService/ListSinkKinds', (r) => {
		const res = create(AuditSinkServiceListSinkKindsResponseSchema, { kinds: [...extra, ...CORE] });
		return r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(AuditSinkServiceListSinkKindsResponseSchema, res)) });
	});
}

test('admin creates webhook sink and sends test', async ({ page }) => {
	const hook = await receiver();
	await loginAsOwner(page);
	await removeSink(page, 'e2e-hook');
	try {
		await page.goto('/settings/audit-export');
		await page.getByRole('button', { name: en.audit_export_add }).first().click();
		const drawer = page.getByRole('dialog', { name: en.audit_export_add });
		await drawer.getByLabel(en.audit_export_name).fill('e2e-hook');
		await choose(drawer.getByLabel(en.audit_export_format), en.audit_export_format_native);
		await drawer.getByLabel(en.audit_export_url).fill(hook.url);
		await drawer.getByRole('button', { name: en.audit_export_create }).click();

		// the generated secret is shown once
		const shown = page.getByRole('dialog', { name: en.audit_export_secret_title });
		await expect(shown.locator('code')).toHaveText(/^whsec_/);
		await page.keyboard.press('Escape');
		await expect(shown).toHaveCount(0);
		await page.reload();
		await expect(page.getByRole('row').filter({ hasText: 'e2e-hook' })).toBeVisible();
		await expect(page.getByText(/whsec_/)).toHaveCount(0);

		await rowMenu(page, 'e2e-hook', en.audit_export_test);
		await expect(page.getByText(en.audit_export_test_ok)).toBeVisible();
		// the export job may deliver other batches too: find the test event
		const isTest = (body: string) => (JSON.parse(body) as { action: string }[]).some((e) => e.action === 'audit.test');
		await expect.poll(() => hook.deliveries.some((d) => isTest(d.body))).toBe(true);
		const delivery = hook.deliveries.find((d) => isTest(d.body))!;
		expect(String(delivery.headers['webhook-signature'])).toMatch(/^v1,/);
	} finally {
		await removeSink(page, 'e2e-hook');
		hook.close();
	}
});

test('cef is offered only for syslog', async ({ page }) => {
	await loginAsOwner(page);
	await page.goto('/settings/audit-export');
	await page.getByRole('button', { name: en.audit_export_add }).first().click();
	const drawer = page.getByRole('dialog', { name: en.audit_export_add });
	const format = drawer.getByLabel(en.audit_export_format);
	await format.click();
	await expect(page.getByRole('option', { name: en.audit_export_format_native, exact: true })).toBeVisible();
	await expect(page.getByRole('option', { name: en.audit_export_format_cef, exact: true })).toHaveCount(0);
	await page.keyboard.press('Escape');
	await choose(drawer.getByLabel(en.audit_export_kind), en.audit_export_kind_syslog);
	await choose(format, en.audit_export_format_cef);
	// leaving syslog drops cef
	await choose(drawer.getByLabel(en.audit_export_kind), en.audit_export_kind_otlp);
	await expect(format).toHaveText(en.audit_export_format_ocsf);
});

test('reset and delete sink', async ({ page }) => {
	await loginAsOwner(page);
	await removeSink(page, 'e2e-reset');
	await rpc(page, svc + 'Create', {
		sink: { name: 'e2e-reset', kind: 'webhook', format: 'ocsf', categories: ['audit'], config: { url: 'http://127.0.0.1:9/hook' }, enabled: false }
	});
	try {
		await page.goto('/settings/audit-export');
		const row = page.getByRole('row').filter({ hasText: 'e2e-reset' });
		await expect(row.getByText(en.audit_export_disabled)).toBeVisible();

		// the dialog starts a day back
		await rowMenu(page, 'e2e-reset', en.audit_export_reset);
		const reset = page.getByRole('dialog', { name: en.audit_export_reset });
		await reset.getByRole('button', { name: en.audit_export_reset }).click();
		await expect(page.getByText(en.audit_export_reset_done)).toBeVisible();
		await expect(reset).toHaveCount(0);

		await rowMenu(page, 'e2e-reset', en.audit_export_delete);
		await page.getByRole('dialog', { name: en.audit_export_delete }).getByRole('button', { name: en.audit_export_delete }).click();
		await expect(row).toHaveCount(0);
	} finally {
		await removeSink(page, 'e2e-reset');
	}
});

test('failing sink shows banner', async ({ page }) => {
	await loginAsOwner(page);
	let since = new Date(Date.now() - 2 * 3_600_000);
	await page.route('**/werbot.v1.AuditSinkService/List', (r) => {
		const res = create(AuditSinkServiceListResponseSchema, {
			sinks: [{ id: '019d0000-0000-7000-8000-0000000000a1', name: 'e2e-siem', kind: 'webhook', format: 'ocsf', enabled: true, failingSince: timestampFromDate(since) }]
		});
		return r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(AuditSinkServiceListResponseSchema, res)) });
	});
	const banner = page.getByRole('status').filter({ hasText: 'e2e-siem' });

	await page.goto('/');
	await expect(banner).toBeVisible();
	await banner.getByRole('link', { name: en.audit_export_banner_link }).click();
	await expect(page).toHaveURL(/\/settings\/audit-export$/);
	await expect(banner).toBeVisible();

	since = new Date(Date.now() - 30 * 60_000);
	const listed = page.waitForResponse('**/werbot.v1.AuditSinkService/List');
	await page.goto('/');
	await listed;
	await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
	await expect(banner).toHaveCount(0);
});

test('member has no audit export', async ({ page }) => {
	await page.goto('/login');
	await loginWithNext(page, BOB);
	await expect(page).toHaveURL('/');
	await page.goto('/profile');
	await expect(page.getByRole('link', { name: en.audit_export_title })).toHaveCount(0);
	// a page of managers leads a member to the dashboard, which asks for nothing that is refused
	await page.goto('/settings/audit-export');
	await expect(page).toHaveURL('/');
	await expect(page.locator('.miso-toast')).toHaveCount(0);
});

test('kinds come from ListSinkKinds', async ({ page }) => {
	await loginAsOwner(page);
	await sinkKinds(page, [{ kind: 'x_kind', formats: ['native'], feature: '' }]);
	await page.goto('/settings/audit-export');
	await page.getByRole('button', { name: en.audit_export_add }).first().click();
	const drawer = page.getByRole('dialog', { name: en.audit_export_add });
	await choose(drawer.getByLabel(en.audit_export_kind), 'x_kind');
	await expect(drawer.getByLabel(en.audit_export_format)).toHaveText(en.audit_export_format_native);
	await expect(drawer.getByLabel(en.audit_export_config_json)).toBeVisible();
	await expect(drawer.getByLabel(en.audit_export_secret_module)).toHaveAttribute('type', 'password');
	await expect(drawer.getByLabel(en.audit_export_url)).toHaveCount(0);
});

test('unlicensed kinds are hidden', async ({ page }) => {
	await loginAsOwner(page);
	await sinkKinds(page, [{ kind: 'splunk_hec', formats: ['ocsf', 'native'], feature: 'siem' }]);
	await page.goto('/settings/audit-export');
	await page.getByRole('button', { name: en.audit_export_add }).first().click();
	await page.getByRole('dialog', { name: en.audit_export_add }).getByLabel(en.audit_export_kind).click();
	// the core kinds in their own order, before module kinds; splunk_hec is not licensed
	await expect(page.getByRole('option')).toHaveText([en.audit_export_kind_webhook, en.audit_export_kind_syslog, en.audit_export_kind_otlp]);
});

test('a sink of an unlicensed kind is read-only', async ({ page }) => {
	await loginAsOwner(page);
	await sinkKinds(page, [{ kind: 'splunk_hec', formats: ['ocsf', 'native'], feature: 'siem' }]);
	await page.route('**/werbot.v1.AuditSinkService/List', (r) => {
		const res = create(AuditSinkServiceListResponseSchema, {
			sinks: [{ id: '019d0000-0000-7000-8000-0000000000b1', name: 'e2e-splunk', kind: 'splunk_hec', format: 'ocsf', categories: ['audit'], enabled: true,
				hasSecret: true, config: {}, configJson: '{"url": "https://splunk.example.test"}' }]
		});
		return r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(AuditSinkServiceListResponseSchema, res)) });
	});
	await page.goto('/settings/audit-export');
	await page.getByRole('button', { name: 'e2e-splunk' }).click();
	const drawer = page.getByRole('dialog', { name: 'e2e-splunk' });
	await expect(drawer.getByText(en.audit_export_kind_unlicensed)).toBeVisible();
	await expect(drawer.getByLabel(en.audit_export_config_json)).toBeDisabled();
	await expect(drawer.getByLabel(en.audit_export_config_json)).toHaveValue('{"url": "https://splunk.example.test"}');
	await expect(drawer.getByLabel(en.audit_export_secret_module)).toHaveValue('');
	await expect(drawer.getByRole('button', { name: en.settings_save })).toBeDisabled();
});
