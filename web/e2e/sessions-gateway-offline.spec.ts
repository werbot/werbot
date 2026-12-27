import type { MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { ListSessionsResponseSchema, SessionSchema, SessionServiceGetSessionResponseSchema, TerminateOutcome, TerminateSessionResponseSchema } from '../src/lib/gen/werbot/v1/session_pb';
import { loginAsOwner } from './support/auth';
import { answer } from './support/rpc';

const SVC = '**/werbot.v1.SessionService/';

// a gateway that loses its link takes minutes: the answers of a server that has lost one
test('a session of an offline gateway may still run and can be terminated', async ({ page }) => {
	await loginAsOwner(page);
	const open = { id: '019d0000-0000-7000-8000-000000000001', userLogin: 'alice', resourceName: 'open', kind: 'terminal', startedAt: timestampFromMs(Date.now() - 60_000), live: true };
	const lost = { ...open, id: '019d0000-0000-7000-8000-000000000002', resourceName: 'lost', live: false, endedAt: timestampFromMs(Date.now()), endReason: 'gateway_lost', gatewayAway: true, endRequested: false };
	let list: MessageInitShape<typeof SessionSchema>[] = [open, lost];
	let outcome = TerminateOutcome.PENDING;
	await answer(page, SVC + 'ListSessions', ListSessionsResponseSchema, () => ({ sessions: list, total: list.length, gatewayAway: 1 }));
	await answer(page, SVC + 'GetSession', SessionServiceGetSessionResponseSchema, () => ({ session: lost }));
	await answer(page, SVC + 'TerminateSession', TerminateSessionResponseSchema, () => {
		if (outcome === TerminateOutcome.ENDED) list = [lost];
		else lost.endRequested = true;
		return { outcome };
	});
	const terminate = async () => {
		await page.getByRole('dialog').getByLabel(en.live_terminate_reason).fill('left open');
		await page.getByRole('dialog').getByRole('button', { name: en.live_terminate_confirm }).click();
	};
	const row = (name: string) => page.getByRole('row').filter({ hasText: name });

	await page.setViewportSize({ width: 390, height: 844 });
	await page.goto('/');
	const counters = page.locator('.pills__item');
	await expect(counters).toHaveCount(4);
	// each number stays beside its own label
	for (const item of await counters.all()) expect(await item.evaluate((e) => e.scrollWidth - e.clientWidth)).toBeLessThanOrEqual(0);

	await page.goto('/sessions');
	const badge = row('lost').getByText(en.sessions_gateway_away, { exact: true });
	expect(await badge.evaluate((e) => e.scrollHeight - e.clientHeight)).toBeLessThanOrEqual(0); // one line, inside its pill

	await row('lost').getByRole('button', { name: en.common_more }).click();
	await page.getByRole('menuitem', { name: en.live_terminate }).click();
	await terminate();
	await expect(page.getByText(en.live_terminate_pending)).toBeVisible();
	await expect(row('lost').getByText(en.sessions_end_requested, { exact: true })).toBeVisible();

	// the list is read again: a session that has ended does not stay in it as active
	outcome = TerminateOutcome.ENDED;
	await row('open').getByRole('button', { name: en.common_more }).click();
	await page.getByRole('menuitem', { name: en.live_terminate }).click();
	await terminate();
	await expect(page.getByText(en.live_terminated)).toBeVisible();
	await expect(row('open')).toHaveCount(0);

	await page.goto(`/sessions/${lost.id}`);
	await expect(page.getByText(en.sessions_end_requested, { exact: true })).toBeVisible();
	for (const path of ['', '/live']) {
		await page.goto(`/sessions/${lost.id}${path}`);
		await expect(page.getByText(en.sessions_gateway_away_hint.split('{time}')[1])).toBeVisible();
		await expect(page.getByText('gateway_lost')).toHaveCount(0); // it is not known whether it has ended
		await expect(page.getByRole('button', { name: en.live_terminate, exact: true })).toBeVisible();
		await expect(page.getByTestId('xterm')).toHaveCount(0);
	}
});
