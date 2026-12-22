import { create, toBinary, type DescMessage, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { expect, test, type Page } from '@playwright/test';
import { DeleteStorageResponseSchema, GetStorageResponseSchema, SetStorageResponseSchema } from '../src/lib/gen/werbot/v1/organization_pb';
import { GetFeaturesResponseSchema } from '../src/lib/gen/werbot/v1/system_pb';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext } from './support/auth';
import { rpc } from './support/rpc';
import { shot } from './support/screens';

const PAGE = '/settings/organization';
const SVC = '**/werbot.v1.OrgStorageService/';
const STORAGE = { endpoint: 'https://s3.example.test', bucket: 'recordings', prefix: 'werbot/', region: 'eu-west-1', accessKey: 'AKIAE2E', verifiedAt: timestampFromDate(new Date('2026-12-22T12:00:00Z')) };

const screen = (page: Page, name: string) => shot(page, `sdd/stage47-org-data/screens/47b-storage-${name}.png`);
const field = (page: Page, label: string) => page.getByLabel(label, { exact: true });
const button = (page: Page, name: string) => page.getByRole('button', { name, exact: true });

async function answer<S extends DescMessage>(page: Page, url: string, schema: S, init: () => MessageInitShape<S>) {
	await page.route(url, (r) => r.fulfill({ status: 200, contentType: 'application/proto', body: Buffer.from(toBinary(schema, create(schema, init()))) }));
}

// a bucket the e2e server cannot have: it takes no private address. The mocks keep it as the server would.
async function savedBucket(page: Page) {
	const sent = { set: 0, delete: 0 };
	let storage: typeof STORAGE | undefined = STORAGE;
	await answer(page, SVC + 'GetStorage', GetStorageResponseSchema, () => ({ storage, recordingsLeft: storage ? 3n : 0n }));
	await answer(page, SVC + 'SetStorage', SetStorageResponseSchema, () => (sent.set++, { storage, recordingsLeft: 3n }));
	await answer(page, SVC + 'DeleteStorage', DeleteStorageResponseSchema, () => (sent.delete++, (storage = undefined), { recordingsLeft: 3n }));
	return sent;
}

async function open(page: Page) {
	await page.goto(PAGE);
	await expect(page.getByRole('heading', { name: en.orgdata_title, exact: true })).toBeVisible();
}

// neither the dialog nor its body scrolls at the 1280x720 of the project
async function fits(page: Page, title: string) {
	const dialog = page.getByRole('dialog', { name: title });
	await expect(dialog).toBeVisible();
	// the fade and the scale of the dialog have ended, so the check and the screenshot see it as it stays
	await expect.poll(() => dialog.evaluate((el) => el.parentElement!.getAnimations({ subtree: true }).length)).toBe(0);
	const overflow = await dialog.evaluate((el) =>
		[el, ...el.querySelectorAll('*')].filter((n) => getComputedStyle(n).overflowY !== 'visible' && n.scrollHeight > n.clientHeight + 1).map((n) => n.className)
	);
	expect(overflow).toEqual([]);
	expect(page.viewportSize()).toEqual({ width: 1280, height: 720 });
	const box = (await dialog.boundingBox())!;
	expect(box.y + box.height).toBeLessThanOrEqual(720);
	return dialog;
}

test('a refused address stands at its field and a failed check is a toast', async ({ page }) => {
	await loginAsOwner(page);
	await open(page);
	await expect(page.getByText(en.orgdata_to_installation)).toBeVisible();
	await expect(button(page, en.orgdata_remove)).toHaveCount(0);
	await screen(page, 'empty');

	// a dot at the end of the host: the server refuses the spelling
	await field(page, en.orgdata_endpoint).fill('https://bucket.example.test.');
	await field(page, en.orgdata_bucket).fill('recordings');
	await field(page, en.orgdata_access_key).fill('AKIAE2E');
	await field(page, en.orgdata_secret).fill('e2e-secret-key');
	await button(page, en.orgdata_save).click();
	await expect(field(page, en.orgdata_endpoint)).toHaveAttribute('aria-invalid', 'true');
	await expect(page.getByText(en.orgdata_endpoint_refused)).toBeVisible();
	await screen(page, 'field-error');

	// .invalid never resolves: the check of the bucket fails and reaches no host
	await field(page, en.orgdata_endpoint).fill('https://bucket.invalid');
	await expect(page.getByText(en.orgdata_endpoint_refused)).toHaveCount(0);
	await button(page, en.orgdata_save).click();
	const failed = en.orgdata_check_failed.split('{code}')[0].replace('{operation}', en.orgdata_check_put);
	await expect(page.locator('.miso-toast').filter({ hasText: failed })).toBeVisible({ timeout: 15_000 });
	// the secret stays for the retry and nothing was saved
	await expect(field(page, en.orgdata_secret)).toHaveValue('e2e-secret-key');
	await expect(button(page, en.orgdata_remove)).toHaveCount(0);
});

test('a change and a removal ask in dialogs that name the recordings left', async ({ page }) => {
	await loginAsOwner(page);
	const sent = await savedBucket(page);
	await open(page);
	await expect(page.getByText(en.orgdata_recordings_here.replace('{count}', '3'))).toBeVisible();
	await expect(field(page, en.orgdata_bucket)).toHaveValue(STORAGE.bucket);
	await expect(field(page, en.orgdata_secret)).toHaveValue('');
	await screen(page, 'saved');

	const warning = en.orgdata_unreadable_warning.replace('{count}', '3');
	await field(page, en.orgdata_bucket).fill('recordings-2');
	await field(page, en.orgdata_secret).fill('e2e-secret-key');
	await button(page, en.orgdata_save).click();
	const change = await fits(page, en.orgdata_change_title);
	await expect(change.getByText(warning)).toBeVisible();
	await screen(page, 'change-dialog');
	await change.getByRole('button', { name: en.common_cancel }).click();
	await expect(change).toHaveCount(0);
	expect(sent.set).toBe(0);
	await expect(field(page, en.orgdata_bucket)).toHaveValue('recordings-2');

	await button(page, en.orgdata_save).click();
	await (await fits(page, en.orgdata_change_title)).getByRole('button', { name: en.orgdata_save }).click();
	await expect(page.locator('.miso-toast').filter({ hasText: en.orgdata_saved })).toBeVisible();
	expect(sent.set).toBe(1);
	// the role is gone while the dialog still fades: wait for its overlay
	await expect(page.locator('.miso-modal-overlay')).toHaveCount(0);
	await expect(field(page, en.orgdata_secret)).toHaveValue('');

	await button(page, en.orgdata_remove).click();
	const remove = await fits(page, en.orgdata_remove);
	await expect(remove.getByText(warning)).toBeVisible();
	await screen(page, 'remove-dialog');
	expect(sent.delete).toBe(0);
	await remove.getByRole('button', { name: en.orgdata_remove }).click();
	await expect(page.getByText(en.orgdata_to_installation)).toBeVisible();
	expect(sent.delete).toBe(1);
	await expect(button(page, en.orgdata_remove)).toHaveCount(0);
});

test('an admin reads the settings and changes nothing', async ({ page, browser }) => {
	await loginAsOwner(page);
	type Member = { user: { id: string; email: string }; role: string };
	const bob = (await rpc<{ members: Member[] }>(page, 'werbot.v1.MemberService/ListMembers', {})).members.find((m) => m.user.email === BOB.email)!;
	await rpc(page, 'werbot.v1.MemberService/UpdateMemberRole', { userId: bob.user.id, role: 'ROLE_ADMIN' });
	const ctx = await browser.newContext();
	try {
		const admin = await ctx.newPage();
		await admin.goto('/login');
		await loginWithNext(admin, BOB);
		await expect(admin).toHaveURL('/');
		await savedBucket(admin);
		await open(admin);
		await expect(admin.getByText(en.orgdata_owner_only)).toBeVisible();
		await expect(admin.getByText(STORAGE.endpoint, { exact: true })).toBeVisible();
		await expect(button(admin, en.orgdata_save)).toHaveCount(0);
		await expect(button(admin, en.orgdata_remove)).toHaveCount(0);
		await expect(admin.locator('main input')).toHaveCount(0);
		await screen(admin, 'admin');
	} finally {
		await ctx.close();
		await rpc(page, 'werbot.v1.MemberService/UpdateMemberRole', { userId: bob.user.id, role: bob.role });
	}
});

// the e2e server has no source of plans, so the answer of GetFeatures is made here
test('a plan without an own bucket shows the banner and still removes one', async ({ page }) => {
	await loginAsOwner(page);
	await answer(page, '**/werbot.v1.SystemService/GetFeatures', GetFeaturesResponseSchema, () => ({ plan: 'free', planState: 'free', planLimits: { own_storage: 0n } }));
	await savedBucket(page);
	await open(page);
	await expect(page.getByRole('status').filter({ hasText: en.orgdata_not_in_plan })).toBeVisible();
	await expect(button(page, en.orgdata_save)).toHaveCount(0);
	await expect(button(page, en.orgdata_remove)).toBeVisible();
	await expect(page.locator('main input')).toHaveCount(0);
	await screen(page, 'no-plan');
});
