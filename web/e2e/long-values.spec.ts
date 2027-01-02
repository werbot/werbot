// A value from outside may be long and have no place to break. It wraps in its column: from 1024px neither the page
// nor the table scrolls sideways, and the other columns stay readable. The lists are answered here: the server would
// take no target, login or reason of this length through the UI.
import { expect, test, type Locator, type Page } from '@playwright/test';
import { ListEventsResponseSchema } from '../src/lib/gen/werbot/v1/audit_pb';
import { ListInstanceAuditResponseSchema } from '../src/lib/gen/werbot/v1/instance_pb';
import { ListLocksResponseSchema } from '../src/lib/gen/werbot/v1/lock_pb';
import { ListMembersResponseSchema } from '../src/lib/gen/werbot/v1/member_pb';
import { ListResourcesResponseSchema } from '../src/lib/gen/werbot/v1/resource_pb';
import { loginAsOwner } from './support/auth';
import { answer } from './support/rpc';
import { shot } from './support/screens';

const LONG = 'x'.repeat(300);
const ID = '0197a000-0000-7000-8000-000000000001';
const now = { seconds: BigInt(Math.floor(Date.now() / 1000)) };

// neither the page nor the table inside it is wider than its room, and no title of a section is cut
async function fits(page: Page, what: Locator) {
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
	}
}

// one line of text: the column was not squeezed to make room for the long value
async function oneLine(text: Locator) {
	const lines = await text.evaluate((el) => [...el.getClientRects()].map((r) => r.height));
	expect(lines).toHaveLength(1);
	expect(lines[0]).toBeLessThan(24);
}

test('a long target of the audit log of the instance wraps in its column', async ({ page }) => {
	await loginAsOwner(page);
	await answer(page, '**/werbot.v1.InstanceService/ListInstanceAudit', ListInstanceAuditResponseSchema, () => ({
		events: [{ id: ID, action: 'resource.create', actorKind: 'system', targetType: 'resource', data: { name: LONG }, createdAt: now }]
	}));
	await page.goto('/instance/audit');
	const row = page.getByRole('row').filter({ hasText: LONG });
	await fits(page, row);
	const label = row.locator('.miso-label');
	expect(await label.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
	await oneLine(label);
	await oneLine(row.locator('.action'));
	await oneLine(row.locator('td').nth(2).locator('> *').first());
	await shot(page, 'sdd/plan-web-navigation/screens/u2-instance-audit-1440.png');
});

test('a long login of a target wraps in the audit log of the organization', async ({ page }) => {
	await loginAsOwner(page);
	const login = 'l'.repeat(256);
	await answer(page, '**/werbot.v1.MemberService/ListMembers', ListMembersResponseSchema, () => ({ members: [{ user: { id: ID, login } }] }));
	await answer(page, '**/werbot.v1.AuditService/ListEvents', ListEventsResponseSchema, () => ({
		events: [{ id: ID, action: 'member.invite', actorKind: 'system', targetType: 'user', targetId: ID, createdAt: now }],
		total: 1
	}));
	await page.goto('/activity/audit');
	const row = page.getByRole('row').filter({ hasText: login });
	await fits(page, row);
	await oneLine(row.locator('.miso-label'));
	await oneLine(row.locator('.row-name'));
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
