// A value from outside may be long and have no place to break. It wraps in its column: from 1024px neither the page
// nor the table scrolls sideways, and the other columns stay readable. The lists are answered here: the server would
// take no target, login or reason of this length through the UI.
import { expect, test, type Locator, type Page } from '@playwright/test';
import { ListEventsResponseSchema } from '../src/lib/gen/werbot/v1/audit_pb';
import { ListInstanceAuditResponseSchema } from '../src/lib/gen/werbot/v1/instance_pb';
import { ListLocksResponseSchema } from '../src/lib/gen/werbot/v1/lock_pb';
import { ListMembersResponseSchema } from '../src/lib/gen/werbot/v1/member_pb';
import { ListResourcesResponseSchema } from '../src/lib/gen/werbot/v1/resource_pb';
import { ListSecretStoresResponseSchema } from '../src/lib/gen/werbot/v1/secret_store_pb';
import { Role } from '../src/lib/gen/werbot/v1/user_pb';
import { loginAsOwner } from './support/auth';
import { answer } from './support/rpc';
import { shot } from './support/screens';

const LONG = 'x'.repeat(300);
const ID = '0197a000-0000-7000-8000-000000000001';
const now = { seconds: BigInt(Math.floor(Date.now() / 1000)) };

// one line of text: the value was not broken to make room for a long one
async function oneLine(text: Locator) {
	const lines = await text.evaluate((el) => {
		const range = document.createRange();
		range.selectNodeContents(el);
		return new Set([...range.getClientRects()].map((r) => Math.round(r.top + r.height / 2))).size;
	});
	expect.soft(lines, String(text)).toBe(1);
}

// neither the page nor the table inside it is wider than its room, and the usual values beside the long one keep
// their line
async function fits(page: Page, what: Locator, short: Locator[] = []) {
	await expect(what).toBeVisible();
	for (const width of [1024, 1440]) {
		await page.setViewportSize({ width, height: 900 });
		const over = () =>
			page.evaluate(() => {
				const main = document.querySelector('main')!;
				const table = main.querySelector('table')!;
				return [main.scrollWidth - main.clientWidth, table.offsetWidth - table.parentElement!.clientWidth];
			});
		await expect.poll(over, { message: `how far past the page and the table box at ${width}` }).toEqual([0, 0]);
		for (const value of short) await oneLine(value);
	}
}

test('a long target of the audit log of the instance wraps in its column', async ({ page }) => {
	await loginAsOwner(page);
	await answer(page, '**/werbot.v1.InstanceService/ListInstanceAudit', ListInstanceAuditResponseSchema, () => ({
		events: [{ id: ID, action: 'support_access.request_approved', actorKind: 'system', targetType: 'resource', data: { name: LONG }, createdAt: now }]
	}));
	await page.goto('/instance/audit');
	const row = page.getByRole('row').filter({ hasText: LONG });
	const label = row.locator('.miso-label');
	await fits(page, row, [row.locator('.action'), label, row.locator('time')]);
	expect(await label.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
	await shot(page, 'sdd/plan-web-navigation/screens/u2-instance-audit-1440.png');
});

test('a long login of a target wraps in the audit log of the organization', async ({ page }) => {
	await loginAsOwner(page);
	const login = 'l'.repeat(256);
	await answer(page, '**/werbot.v1.MemberService/ListMembers', ListMembersResponseSchema, () => ({ members: [{ user: { id: ID, login } }] }));
	await answer(page, '**/werbot.v1.AuditService/ListEvents', ListEventsResponseSchema, () => ({
		events: [{ id: ID, action: 'support_access.request_approved', actorKind: 'system', targetType: 'user', targetId: ID, createdAt: now }],
		total: 1
	}));
	await page.goto('/activity/audit');
	const row = page.getByRole('row').filter({ hasText: login });
	await fits(page, row, [row.locator('.row-name'), row.locator('.miso-label'), row.locator('time')]);
});

test('a long reason of a lock wraps in its column', async ({ page }) => {
	await loginAsOwner(page);
	await answer(page, '**/werbot.v1.LockService/ListLocks', ListLocksResponseSchema, () => ({
		locks: [{ id: ID, targetType: 'user', targetId: LONG, reason: LONG, createdBy: LONG, createdAt: now }]
	}));
	await page.goto('/activity/locks');
	await fits(page, page.getByRole('row').filter({ hasText: LONG }));
});

// the name cell of a list is shared (CellLead), so this stands for every list with a lead
test('a long name, address and label of a resource wrap in their columns', async ({ page }) => {
	await loginAsOwner(page);
	const name = 'n'.repeat(63);
	await answer(page, '**/werbot.v1.ResourceService/ListResources', ListResourcesResponseSchema, () => ({
		resources: [{ id: ID, name, type: 'ssh', configJson: JSON.stringify({ host: 'h'.repeat(253), port: 22 }), labels: { ['k'.repeat(63)]: 'v'.repeat(63) } }]
	}));
	await page.goto('/resources');
	await fits(page, page.getByRole('row').filter({ hasText: name }));
});

// below 1024px the box of a table scrolls: nothing in it is broken to make it narrower
test('usual values of a table keep their line and their whole text on narrow screens', async ({ page }) => {
	await loginAsOwner(page);
	await answer(page, '**/werbot.v1.SecretStoreService/ListSecretStores', ListSecretStoresResponseSchema, () => ({
		stores: [{ id: ID, name: 'Administrators', kind: 'vault', address: 'https://vault.internal.example.com:8200', authMethod: 'token' }]
	}));
	await answer(page, '**/werbot.v1.MemberService/ListMembers', ListMembersResponseSchema, () => ({
		members: [{ user: { id: ID, login: 'konstantin.petrov', name: 'Konstantin Petrov', email: 'konstantin.petrov@example.com' }, role: Role.ADMIN, joinedAt: now }]
	}));
	await answer(page, '**/werbot.v1.ResourceService/ListResources', ListResourcesResponseSchema, () => ({
		resources: [{ id: ID, name: 'production-database', type: 'ssh', configJson: '{"host":"db.internal.example.com","port":22}', labels: { env: 'production' } }]
	}));
	for (const width of [390, 1024]) {
		await page.setViewportSize({ width, height: 900 });
		await page.goto('/resources/secret-stores');
		const store = page.getByRole('row').filter({ hasText: 'Administrators' });
		await expect(store).toBeVisible();
		await oneLine(store.locator('.row-name'));
		await oneLine(store.locator('td').nth(1));
		await page.goto('/people/members');
		await oneLine(page.getByRole('cell', { name: 'konstantin.petrov', exact: true }));
		await page.goto('/resources');
		const pill = page.getByRole('row').filter({ hasText: 'production-database' }).getByText('env=production', { exact: true });
		await expect(pill).toBeVisible();
		expect(await pill.evaluate((el) => el.scrollWidth - el.clientWidth), `env=production at ${width}`).toBeLessThanOrEqual(0);
	}
});
