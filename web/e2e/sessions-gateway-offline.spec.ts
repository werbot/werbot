import type { MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromMs } from '@bufbuild/protobuf/wkt';
import { expect, test } from '@playwright/test';
import en from '../messages/en.json' with { type: 'json' };
import { ListSessionsResponseSchema, SessionSchema, SessionServiceGetSessionResponseSchema, TerminateOutcome, TerminateSessionResponseSchema } from '../src/lib/gen/werbot/v1/session_pb';
import { loginAsOwner } from './support/auth';
import { answer } from './support/rpc';
import { shot } from './support/screens';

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
	// each number and its label stay inside their own cell
	for (const item of await counters.all()) expect(await item.evaluate((e) => e.scrollWidth - e.clientWidth)).toBeLessThanOrEqual(0);

	await page.goto('/activity/sessions');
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

	await page.goto(`/activity/sessions/${lost.id}`);
	await expect(page.getByText(en.sessions_end_requested, { exact: true })).toBeVisible();
	for (const path of ['', '/live']) {
		await page.goto(`/activity/sessions/${lost.id}${path}`);
		await expect(page.getByText(en.sessions_gateway_away_hint.split('{time}')[1])).toBeVisible();
		await expect(page.getByText('gateway_lost')).toHaveCount(0); // it is not known whether it has ended
		await expect(page.getByRole('button', { name: en.live_terminate, exact: true })).toBeVisible();
		await expect(page.getByTestId('xterm')).toHaveCount(0);
	}
});

test('a cluster session of an offline gateway and its commands may still run', async ({ page }) => {
	await loginAsOwner(page);
	const started = { userLogin: 'alice', resourceName: 'cluster', startedAt: timestampFromMs(Date.now() - 60_000) };
	const lost = { ...started, endedAt: timestampFromMs(Date.now()), endReason: 'gateway_lost', gatewayAway: true };
	const parent = { ...lost, id: '019d0000-0000-7000-8000-000000000010', kind: 'http', endRequested: false };
	const child = (n: number, target: string, state: object) => ({ id: `019d0000-0000-7000-8000-00000000002${n}`, parentId: parent.id, kind: 'exec', command: 'sleep 600', target, ...state });
	const children: MessageInitShape<typeof SessionSchema>[] = [
		child(0, 'default/away/app', lost),
		child(1, 'default/asked/app', { ...lost, endRequested: true }),
		child(2, 'default/over/app', { ...started, endedAt: timestampFromMs(Date.now()) })
	];
	await answer(page, SVC + 'ListSessions', ListSessionsResponseSchema, () => ({ sessions: children, total: children.length }));
	await answer(page, SVC + 'GetSession', SessionServiceGetSessionResponseSchema, () => ({ session: parent }));
	await answer(page, SVC + 'TerminateSession', TerminateSessionResponseSchema, () => {
		parent.endRequested = true;
		return { outcome: TerminateOutcome.PENDING };
	});
	const row = (name: string) => page.getByRole('row').filter({ hasText: `default/${name}/app` });
	const badge = (name: string, text: string) => row(name).getByText(text, { exact: true });

	await page.setViewportSize({ width: 390, height: 844 });
	await page.goto(`/activity/sessions/${parent.id}`);
	await expect(page.getByText(en.sessions_gateway_away_hint.split('{time}')[1])).toBeVisible();
	await expect(page.getByText(en.sessions_end_unconfirmed, { exact: true })).toBeVisible();
	await expect(page.getByText('gateway_lost')).toHaveCount(0);

	await expect(badge('away', en.sessions_gateway_away)).toBeVisible();
	await expect(badge('away', en.sessions_end_requested)).toHaveCount(0);
	await expect(badge('asked', en.sessions_gateway_away)).toBeVisible();
	await expect(badge('asked', en.sessions_end_requested)).toBeVisible();
	for (const name of ['away', 'asked']) await expect(badge(name, en.sessions_status_ended)).toHaveCount(0); // it is not known
	await expect(badge('over', en.sessions_status_ended)).toBeVisible();
	await expect(badge('over', en.sessions_gateway_away)).toHaveCount(0);
	expect(await badge('asked', en.sessions_gateway_away).evaluate((e) => e.scrollHeight - e.clientHeight)).toBeLessThanOrEqual(0); // one line, inside its pill
	await shot(page, 'screens/kubernetes/session-children-gateway-offline.png');

	// the session can be ended from its own page
	await page.getByRole('button', { name: en.live_terminate, exact: true }).click();
	const drawer = page.getByRole('dialog');
	await drawer.getByLabel(en.live_terminate_reason).fill('left open');
	await drawer.getByRole('button', { name: en.live_terminate_confirm }).click();
	await expect(page.getByText(en.live_terminate_pending)).toBeVisible();
	await expect(page.locator('.detail__props').getByText(en.sessions_end_requested, { exact: true })).toBeVisible();
});
