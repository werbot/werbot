import { readFile } from 'node:fs/promises';
import { gunzipSync } from 'node:zlib';
import type { MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { expect, test, type Cookie, type Download, type Page } from '@playwright/test';
import { ListExportsResponseSchema, type OrgExportSchema } from '../src/lib/gen/werbot/v1/organization_pb';
import en from '../messages/en.json' with { type: 'json' };
import { BOB, loginAsOwner, loginWithNext, OWNER } from './support/auth';
import { fits } from './support/dialog';
import { answer, removeFactors, rpc } from './support/rpc';
import { shot } from './support/screens';
import { addVirtualAuthenticator } from './support/webauthn';

const PAGE = '/settings/organization';
const LIST = 'werbot.v1.OrgExportService/ListExports';

const screen = (page: Page, name: string) => shot(page, `sdd/stage47-org-data/screens/47c-export-${name}.png`);
// the section stands below the storage of recordings
async function sectionScreen(page: Page, name: string) {
	await page.locator('main').evaluate((el) => el.scrollTo(0, el.scrollHeight));
	await screen(page, name);
}
// of the page: the dialog has a button of the same name, also while it fades
const startButton = (page: Page) => page.locator('.ph__toolbar').getByRole('button', { name: en.orgdata_export_start, exact: true });
const rows = (page: Page) => page.locator('main tbody tr');
const nextLine = en.orgdata_export_next.split('{time}')[0];
const missing = (count: number) => en.orgdata_export_missing.replace('{count}', String(count));

async function open(page: Page) {
	await page.goto(PAGE);
	await expect(page.getByText(en.orgdata_export_intro)).toBeVisible();
}

async function useSession(page: Page, cookies: Cookie[]) {
	await page.context().clearCookies();
	await page.context().addCookies(cookies);
}

async function newSession(page: Page): Promise<Cookie[]> {
	await page.context().clearCookies();
	await page.goto('/login');
	await loginWithNext(page);
	await expect(page).toHaveURL('/');
	return page.context().cookies();
}

const stepUp = (page: Page) => page.getByRole('dialog', { name: en.auth_mfa_title });
const confirm = (page: Page) => stepUp(page).getByRole('button', { name: en.auth_mfa_passkey }).click();

async function wholeArchive(file: Download) {
	expect(file.suggestedFilename()).toMatch(/^werbot-export-\d{4}-\d\d-\d\d\.tar\.gz$/);
	const data = await readFile(await file.path());
	expect([...data.subarray(0, 2)]).toEqual([0x1f, 0x8b]);
	expect(gunzipSync(data).includes('manifest.json')).toBe(true);
}

test.describe('a real export', () => {
	// the session that added the passkey: it has a fresh factor, so it can take the passkey away
	let enrolled: Cookie[] | undefined;

	// a hook, and no finally: it runs also when the test ends by its timeout. A passkey that stays would stop the
	// sign-in of every later spec
	test.afterEach(async ({ page }) => {
		if (!enrolled) return;
		await useSession(page, enrolled);
		await removeFactors(page);
	});

	// Needs a database without an export of the last 24 hours, which every run of the suite has: the identity project
	// needs a new one. It uses no session of another spec, since that one may have passed a second factor just now.
	test('an owner starts an export with a second factor, downloads it, and starts no second one', async ({ page }) => {
		test.setTimeout(120_000);
		await addVirtualAuthenticator(page);
		// two sessions from before the passkey have no fresh factor; the third one adds it
		const first = await newSession(page);
		const second = await newSession(page);
		const third = await newSession(page);
		await page.goto('/profile/mfa');
		await page.getByRole('button', { name: en.mfa_passkey_add }).first().click();
		enrolled = third;
		await page.getByRole('dialog', { name: en.mfa_passkey_add }).getByRole('button', { name: en.mfa_passkey_add }).click();
		await expect(page.getByRole('cell', { name: en.mfa_passkey_default_name })).toBeVisible();

		await useSession(page, first);
		await open(page);
		await expect(page.getByText(en.orgdata_export_empty)).toBeVisible();
		await sectionScreen(page, 'empty');
		// a page that does not know of the export to come
		const stale = await page.context().newPage();
		await open(stale);
		// nor does this one, whose dialog is open already
		const asking = await page.context().newPage();
		await open(asking);
		await startButton(asking).click();
		await expect(asking.getByRole('dialog', { name: en.orgdata_export_start })).toBeVisible();

		await startButton(page).click();
		const dialog = await fits(page, en.orgdata_export_start);
		for (const text of [en.orgdata_export_has, en.orgdata_export_has_not, en.orgdata_export_typed, en.orgdata_export_rules]) await expect(dialog.getByText(text)).toBeVisible();
		await screen(page, 'start-dialog');
		await dialog.getByRole('button', { name: en.orgdata_export_start }).click();
		await confirm(page);
		await expect(page.locator('.miso-toast').filter({ hasText: en.orgdata_export_started })).toBeVisible();
		await expect(rows(page)).toHaveCount(1);
		await expect(rows(page).getByText(en.orgdata_export_by.replace('{who}', OWNER.login))).toBeVisible();

		// the page finds the end by itself
		const link = rows(page).getByRole('link');
		await expect(link).toBeVisible({ timeout: 60_000 });
		const { exports } = await rpc<{ exports: { skippedRecordings?: number }[] }>(page, LIST, {});
		// earlier specs may have left a recording without an end
		const skipped = exports[0].skippedRecordings ?? 0;
		await expect(rows(page).getByText(skipped ? en.orgdata_export_incomplete : en.orgdata_export_ready, { exact: true })).toBeVisible();
		if (skipped) await expect(rows(page).getByText(missing(skipped))).toBeVisible();

		const fresh = page.waitForEvent('download');
		await link.click();
		await wholeArchive(await fresh);
		await expect(stepUp(page)).toHaveCount(0);
		await sectionScreen(page, 'downloaded');

		await expect(startButton(page)).toBeDisabled();
		await expect(page.getByText(nextLine)).toBeVisible();
		// one finds out before its dialog opens, the other by the refusal of the server
		await startButton(stale).click();
		await asking.getByRole('dialog', { name: en.orgdata_export_start }).getByRole('button', { name: en.orgdata_export_start }).click();
		for (const other of [stale, asking]) {
			await expect(other.locator('.miso-toast').filter({ hasText: nextLine })).toBeVisible();
			await expect(other.locator('.miso-modal-overlay')).toHaveCount(0);
			await expect(rows(other)).toHaveCount(1);
			await expect(startButton(other)).toBeDisabled();
			await other.close();
		}

		// a session whose factor is old is asked before the file comes, and stays on the page
		await useSession(page, second);
		await open(page);
		let begun = false;
		const asked = page.waitForEvent('download').then((file) => ((begun = true), file));
		await rows(page).getByRole('link').click();
		await expect(stepUp(page)).toBeVisible();
		await screen(page, 'step-up');
		expect(begun).toBe(false);
		await confirm(page);
		await wholeArchive(await asked);
		await expect(page).toHaveURL(PAGE);
	});
});

// exports that lack recordings, failed, expired or were replaced need days or a damaged storage: the answers are made here
type Mocked = MessageInitShape<typeof OrgExportSchema>;
const at = (hoursAgo: number) => timestampFromDate(new Date(Date.now() - hoursAgo * 3_600_000));
const mockList = (page: Page, exports: () => Mocked[]) => answer(page, `**/${LIST}`, ListExportsResponseSchema, () => ({ exports: exports() }));

test('a running export turns into one that is not complete and replaces the one before', async ({ page }) => {
	const old: Mocked[] = [
		{ id: 'c', status: 'failed', failureCode: 'AccessDenied', createdAt: at(60) },
		{ id: 'd', status: 'expired', bytes: 5_000_000n, skippedRecordings: 2, createdAt: at(400), expiresAt: at(230) }
	];
	const before: Mocked = { id: 'b', status: 'ready', bytes: 2_900_000_000n, skippedRecordings: 9, createdAt: at(30), expiresAt: at(-138), downloadUrl: '/api/exports/b' };
	let newest: Mocked[] = [{ id: 'a', status: 'running', createdAt: at(1) }, before];
	await loginAsOwner(page);
	await mockList(page, () => [...newest, ...old]);
	await open(page);
	await expect(rows(page).first().getByText(en.orgdata_export_running, { exact: true })).toBeVisible();
	await expect(rows(page).first().getByRole('link')).toHaveCount(0);
	await expect(startButton(page)).toBeDisabled();
	await expect(page.getByText(en.orgdata_export_one_at_a_time)).toBeVisible();
	await expect(page.getByText(nextLine)).toHaveCount(0);
	await expect(rows(page).nth(2).getByText(en.orgdata_export_failed_code.replace('{code}', 'AccessDenied'))).toBeVisible();
	await expect(rows(page).nth(3).getByText(en.orgdata_export_expired_incomplete)).toBeVisible();
	await sectionScreen(page, 'running');

	newest = [
		{ ...newest[0], status: 'ready', bytes: 3_000_000_000n, skippedRecordings: 7, expiresAt: at(-167), downloadUrl: '/api/exports/a' },
		{ ...before, status: 'expired', downloadUrl: '', replacedBy: 'a' }
	];
	const row = rows(page).first();
	await expect(row.getByText(en.orgdata_export_incomplete, { exact: true })).toBeVisible({ timeout: 15_000 });
	await expect(row.getByText(missing(7))).toBeVisible();
	await expect(row.getByText(en.orgdata_export_ready, { exact: true })).toHaveCount(0);
	await expect(row.getByRole('link')).toHaveAttribute('href', '/api/exports/a');
	const replaced = rows(page).nth(1);
	await expect(replaced.getByText(en.orgdata_export_replaced_incomplete, { exact: true })).toBeVisible();
	await expect(replaced.getByText(en.orgdata_export_replaced_by.split('{time}')[0])).toBeVisible();
	await expect(replaced.getByText(missing(9))).toBeVisible();
	await expect(replaced.getByRole('link')).toHaveCount(0);
	await expect(page.getByText(nextLine)).toBeVisible();
	await sectionScreen(page, 'incomplete');

	// a narrow screen scrolls the table, not the page
	await page.setViewportSize({ width: 390, height: 844 });
	await expect(startButton(page)).toBeVisible();
	expect(await page.locator('main').evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
	await sectionScreen(page, 'narrow');
});

test('the start dialog warns of an export that another owner made since, and scrolls on no screen', async ({ page }) => {
	await loginAsOwner(page);
	let list: Mocked[] = [];
	await mockList(page, () => list);
	await open(page);
	await expect(page.getByText(en.orgdata_export_empty)).toBeVisible();
	list = [{ id: 'b', status: 'ready', bytes: 2_900_000_000n, createdAt: at(30), expiresAt: at(-138), downloadUrl: '/api/exports/b' }];
	await startButton(page).click();
	const dialog = await fits(page, en.orgdata_export_start);
	await expect(dialog.getByText(en.orgdata_export_replaces)).toBeVisible();
	await screen(page, 'replace-dialog');
	for (const [name, phone] of [['narrow', { width: 390, height: 844 }], ['small', { width: 375, height: 667 }]] as const) {
		await page.setViewportSize(phone);
		await fits(page, en.orgdata_export_start, phone);
		await screen(page, `replace-dialog-${name}`);
	}
});

test('an admin sees no exports and a member not even the page', async ({ page, browser }) => {
	await loginAsOwner(page);
	type Member = { user: { id: string; email: string }; role: string };
	const bob = (await rpc<{ members: Member[] }>(page, 'werbot.v1.MemberService/ListMembers', {})).members.find((m) => m.user.email === BOB.email)!;
	const setRole = (role: string) => rpc(page, 'werbot.v1.MemberService/UpdateMemberRole', { userId: bob.user.id, role });
	const ctx = await browser.newContext();
	try {
		await setRole('ROLE_ADMIN');
		const other = await ctx.newPage();
		await other.goto('/login');
		await loginWithNext(other, BOB);
		await expect(other).toHaveURL('/');
		await other.goto(PAGE);
		await expect(other.getByText(en.orgdata_owner_only)).toBeVisible();
		await expect(other.getByText(en.orgdata_export_intro)).toHaveCount(0);
		await expect(startButton(other)).toHaveCount(0);
		await expect(rpc(other, LIST, {})).rejects.toThrow('403');

		await setRole('ROLE_MEMBER');
		await other.goto(PAGE);
		await expect(other).toHaveURL('/');
		await expect(rpc(other, LIST, {})).rejects.toThrow('403');
	} finally {
		await ctx.close();
		await setRole(bob.role);
	}
});
